import type { TurnstileWidgetAdapter } from "./turnstileBoundary";

export const CLOUDFLARE_TURNSTILE_SCRIPT_URL =
	"https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit";
export const DEFAULT_TURNSTILE_SCRIPT_TIMEOUT_MS = 10_000;
export const DEFAULT_TURNSTILE_TOKEN_TIMEOUT_MS = 15_000;
export const DEFAULT_TURNSTILE_INTERACTIVE_TIMEOUT_MS = 120_000;

export interface TurnstileRenderParams {
	sitekey: string;
	execution?: "render" | "execute";
	appearance?: "always" | "execute" | "interaction-only";
	callback?: (token: string) => void;
	"error-callback"?: (errorCode?: string) => boolean | undefined;
	"expired-callback"?: () => void;
	"timeout-callback"?: () => void;
	"before-interactive-callback"?: () => void;
	"after-interactive-callback"?: () => void;
	"unsupported-callback"?: () => void;
}

export interface TurnstileApi {
	render(container: unknown, params: TurnstileRenderParams): string | undefined;
	execute(widgetId: string): void;
	reset(widgetId?: string): void;
	remove(widgetId: string): void;
}

export interface TurnstileScriptElementLike {
	src: string;
	async: boolean;
	defer: boolean;
	getAttribute?(name: string): string | null;
	addEventListener(
		type: "load" | "error",
		listener: () => void,
		options?: { once?: boolean },
	): void;
	removeEventListener(type: "load" | "error", listener: () => void): void;
	remove?(): void;
}

export interface TurnstileDocumentLike {
	createElement(tagName: "script"): TurnstileScriptElementLike;
	querySelectorAll(selector: "script"): Iterable<TurnstileScriptElementLike>;
	head?: { appendChild(node: TurnstileScriptElementLike): unknown } | null;
	documentElement?: {
		appendChild(node: TurnstileScriptElementLike): unknown;
	} | null;
}

export interface LoadTurnstileApiOptions {
	scriptUrl?: string;
	timeoutMs?: number;
	signal?: AbortSignal;
	getWindow?: () => unknown;
	getDocument?: () => TurnstileDocumentLike | null;
}

export interface CloudflareTurnstileAdapterOptions {
	getContainer: () => unknown;
	loadApi?: (signal?: AbortSignal) => Promise<TurnstileApi>;
	tokenTimeoutMs?: number;
	interactiveTimeoutMs?: number;
	onInteractiveChange?: (interactive: boolean) => void;
}

export interface CloudflareTurnstileAdapter extends TurnstileWidgetAdapter {
	dispose(): void;
}

const inflightScriptLoads = new WeakMap<
	TurnstileDocumentLike,
	Map<string, Promise<TurnstileApi>>
>();

function extractTurnstileApi(host: unknown): TurnstileApi | null {
	if (typeof host !== "object" || host === null || !("turnstile" in host)) {
		return null;
	}
	const candidate = (host as { turnstile?: unknown }).turnstile;
	if (typeof candidate !== "object" || candidate === null) {
		return null;
	}
	const api = candidate as Partial<TurnstileApi>;
	if (
		typeof api.render !== "function" ||
		typeof api.execute !== "function" ||
		typeof api.reset !== "function" ||
		typeof api.remove !== "function"
	) {
		return null;
	}
	return api as TurnstileApi;
}

function defaultGetWindow(): unknown {
	return typeof window === "undefined" ? undefined : window;
}

function defaultGetDocument(): TurnstileDocumentLike | null {
	if (typeof document === "undefined") {
		return null;
	}
	return document as unknown as TurnstileDocumentLike;
}

function findExistingScript(
	doc: TurnstileDocumentLike,
	scriptUrl: string,
): TurnstileScriptElementLike | null {
	for (const script of doc.querySelectorAll("script")) {
		if (
			script.src === scriptUrl ||
			script.getAttribute?.("src") === scriptUrl
		) {
			return script;
		}
	}
	return null;
}

function raceWithAbort<T>(
	promise: Promise<T>,
	signal?: AbortSignal,
): Promise<T> {
	if (!signal) {
		return promise;
	}
	if (signal.aborted) {
		return Promise.reject(new Error("turnstile load aborted"));
	}
	return new Promise<T>((resolve, reject) => {
		const onAbort = () => {
			reject(new Error("turnstile load aborted"));
		};
		signal.addEventListener("abort", onAbort, { once: true });
		promise.then(
			(value) => {
				signal.removeEventListener("abort", onAbort);
				resolve(value);
			},
			(error) => {
				signal.removeEventListener("abort", onAbort);
				reject(error);
			},
		);
	});
}

export function loadTurnstileApi(
	options: LoadTurnstileApiOptions = {},
): Promise<TurnstileApi> {
	const scriptUrl = options.scriptUrl ?? CLOUDFLARE_TURNSTILE_SCRIPT_URL;
	const timeoutMs = options.timeoutMs ?? DEFAULT_TURNSTILE_SCRIPT_TIMEOUT_MS;
	const getWindow = options.getWindow ?? defaultGetWindow;
	const getDocument = options.getDocument ?? defaultGetDocument;

	if (options.signal?.aborted) {
		return Promise.reject(new Error("turnstile load aborted"));
	}

	const existingApi = extractTurnstileApi(getWindow());
	if (existingApi) {
		return Promise.resolve(existingApi);
	}

	const doc = getDocument();
	if (!doc) {
		return Promise.reject(new Error("document is unavailable"));
	}

	let docLoads = inflightScriptLoads.get(doc);
	if (!docLoads) {
		docLoads = new Map<string, Promise<TurnstileApi>>();
		inflightScriptLoads.set(doc, docLoads);
	}

	let loadPromise = docLoads.get(scriptUrl);
	if (!loadPromise) {
		const currentDocLoads = docLoads;
		let finished = false;
		const createdPromise = new Promise<TurnstileApi>((resolve, reject) => {
			let scriptEl: TurnstileScriptElementLike | null = null;
			let createdScript = false;
			let timer: ReturnType<typeof globalThis.setTimeout> | null = null;

			const cleanup = () => {
				if (timer !== null) {
					globalThis.clearTimeout(timer);
					timer = null;
				}
				scriptEl?.removeEventListener("load", handleLoad);
				scriptEl?.removeEventListener("error", handleError);
			};

			const removeScriptSafely = () => {
				try {
					scriptEl?.remove?.();
				} catch {
					return;
				}
			};

			const failLoad = (reason: string) => {
				if (finished) {
					return;
				}
				finished = true;
				cleanup();
				removeScriptSafely();
				reject(new Error(reason));
			};

			const handleLoad = () => {
				if (finished) {
					return;
				}
				const api = extractTurnstileApi(getWindow());
				if (!api) {
					failLoad("turnstile api missing after script load");
					return;
				}
				finished = true;
				cleanup();
				resolve(api);
			};

			const handleError = () => {
				failLoad("turnstile script failed to load");
			};

			try {
				scriptEl = findExistingScript(doc, scriptUrl);
				if (!scriptEl) {
					const target = doc.head ?? doc.documentElement;
					if (!target) {
						failLoad("document mount point is unavailable");
						return;
					}
					scriptEl = doc.createElement("script");
					scriptEl.src = scriptUrl;
					scriptEl.async = true;
					scriptEl.defer = true;
					createdScript = true;
				}
			} catch {
				failLoad("failed to prepare turnstile script");
				return;
			}

			timer = globalThis.setTimeout(() => {
				failLoad("turnstile script load timed out");
			}, timeoutMs);

			scriptEl.addEventListener("load", handleLoad, { once: true });
			scriptEl.addEventListener("error", handleError, { once: true });

			if (createdScript) {
				const target = doc.head ?? doc.documentElement;
				if (!target) {
					failLoad("document mount point is unavailable");
					return;
				}
				try {
					target.appendChild(scriptEl);
				} catch {
					failLoad("failed to append turnstile script");
				}
			}
		});

		// Avoid unhandled rejections when every caller aborts before a shared load fails.
		createdPromise.catch(() => {});

		if (!finished) {
			currentDocLoads.set(scriptUrl, createdPromise);
			const clearCachedLoad = () => {
				if (currentDocLoads.get(scriptUrl) === createdPromise) {
					currentDocLoads.delete(scriptUrl);
				}
			};
			void createdPromise.then(clearCachedLoad, clearCachedLoad);
		}
		loadPromise = createdPromise;
	}

	return raceWithAbort(loadPromise, options.signal);
}

interface ActiveTokenRequest {
	id: number;
	settle: (token: string | null) => void;
	setTimer: (ms: number) => void;
}

export function createCloudflareTurnstileAdapter(
	options: CloudflareTurnstileAdapterOptions,
): CloudflareTurnstileAdapter {
	const loadApi =
		options.loadApi ?? ((signal?: AbortSignal) => loadTurnstileApi({ signal }));
	const tokenTimeoutMs =
		options.tokenTimeoutMs ?? DEFAULT_TURNSTILE_TOKEN_TIMEOUT_MS;
	const interactiveTimeoutMs =
		options.interactiveTimeoutMs ?? DEFAULT_TURNSTILE_INTERACTIVE_TIMEOUT_MS;

	let api: TurnstileApi | null = null;
	let widgetId: string | null = null;
	let widgetGeneration = 0;
	let renderedSiteId: string | null = null;
	let renderedContainer: unknown = null;
	let needsResetBeforeExecute = false;
	let disposed = false;
	let interactive = false;
	let requestSeq = 0;
	let activeRequest: ActiveTokenRequest | null = null;
	let executingRequestId: number | null = null;

	const setInteractive = (next: boolean) => {
		if (interactive === next) {
			return;
		}
		interactive = next;
		options.onInteractiveChange?.(next);
	};

	const safeResetWidget = (): boolean => {
		if (!api || widgetId === null) {
			return false;
		}
		try {
			api.reset(widgetId);
			needsResetBeforeExecute = false;
			return true;
		} catch {
			needsResetBeforeExecute = true;
			return false;
		}
	};

	const safeRemoveWidget = () => {
		if (!api || widgetId === null) {
			widgetId = null;
			renderedSiteId = null;
			renderedContainer = null;
			needsResetBeforeExecute = false;
			return;
		}
		const targetWidgetId = widgetId;
		widgetId = null;
		widgetGeneration += 1;
		renderedSiteId = null;
		renderedContainer = null;
		needsResetBeforeExecute = false;
		try {
			api.remove(targetWidgetId);
		} catch {
			return;
		}
	};

	const getExecutingRequest = (
		generation: number,
	): ActiveTokenRequest | null => {
		if (
			disposed ||
			generation !== widgetGeneration ||
			executingRequestId === null ||
			activeRequest?.id !== executingRequestId
		) {
			return null;
		}
		return activeRequest;
	};

	const cancelActiveRequest = (removeWidget: boolean) => {
		executingRequestId = null;
		const current = activeRequest;
		if (current) {
			current.settle(null);
		} else {
			setInteractive(false);
		}
		if (removeWidget) {
			safeRemoveWidget();
		}
	};

	const ensureWidgetRendered = (
		turnstileApi: TurnstileApi,
		container: unknown,
		siteId: string,
		reqId: number,
	): string | null => {
		if (
			widgetId !== null &&
			(renderedSiteId !== siteId || renderedContainer !== container)
		) {
			safeRemoveWidget();
		}

		if (widgetId !== null && needsResetBeforeExecute) {
			if (!safeResetWidget()) {
				safeRemoveWidget();
			}
		}

		if (widgetId !== null) {
			executingRequestId = reqId;
			return widgetId;
		}

		const generation = ++widgetGeneration;
		needsResetBeforeExecute = false;
		executingRequestId = reqId;
		let createdWidgetId: string | undefined;
		try {
			createdWidgetId = turnstileApi.render(container, {
				sitekey: siteId,
				execution: "execute",
				appearance: "interaction-only",
				callback: (token: string) => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					needsResetBeforeExecute = true;
					setInteractive(false);
					const normalized =
						typeof token === "string" && token.trim() !== "" ? token : null;
					req.settle(normalized);
					if (normalized === null) {
						safeRemoveWidget();
					}
				},
				"error-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return true;
					}
					needsResetBeforeExecute = true;
					setInteractive(false);
					req.settle(null);
					safeRemoveWidget();
					// Returning true marks the error handled so Turnstile does not throw an uncaught error.
					return true;
				},
				"expired-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					needsResetBeforeExecute = true;
					setInteractive(false);
					req.settle(null);
					safeRemoveWidget();
				},
				"timeout-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					needsResetBeforeExecute = true;
					setInteractive(false);
					req.settle(null);
					safeRemoveWidget();
				},
				"unsupported-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					needsResetBeforeExecute = true;
					setInteractive(false);
					req.settle(null);
					safeRemoveWidget();
				},
				"before-interactive-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					setInteractive(true);
					req.setTimer(interactiveTimeoutMs);
				},
				"after-interactive-callback": () => {
					const req = getExecutingRequest(generation);
					if (!req) {
						return;
					}
					setInteractive(false);
					req.setTimer(tokenTimeoutMs);
				},
			});
		} catch {
			if (executingRequestId === reqId) {
				executingRequestId = null;
			}
			return null;
		}

		if (typeof createdWidgetId !== "string" || createdWidgetId.trim() === "") {
			if (executingRequestId === reqId) {
				executingRequestId = null;
			}
			return null;
		}

		// If a synchronous callback already settled during render(), remove the widget immediately.
		if (executingRequestId !== reqId) {
			try {
				turnstileApi.remove(createdWidgetId);
			} catch {
				return null;
			}
			return null;
		}

		widgetId = createdWidgetId;
		renderedSiteId = siteId;
		renderedContainer = container;
		return createdWidgetId;
	};

	const getToken = async (
		siteId: string,
		signal?: AbortSignal,
	): Promise<string | null> => {
		const trimmedSiteId = siteId.trim();
		if (disposed || signal?.aborted || trimmedSiteId === "") {
			return null;
		}

		if (!options.getContainer()) {
			return null;
		}

		const hadActiveRequest = activeRequest !== null;
		cancelActiveRequest(hadActiveRequest);
		const reqId = ++requestSeq;

		return new Promise<string | null>((resolve) => {
			let settled = false;
			let timer: ReturnType<typeof globalThis.setTimeout> | null = null;
			const loadAbortController = new AbortController();

			const clearTimer = () => {
				if (timer !== null) {
					globalThis.clearTimeout(timer);
					timer = null;
				}
			};

			const settle = (token: string | null) => {
				if (settled) {
					return;
				}
				settled = true;
				clearTimer();
				signal?.removeEventListener("abort", handleAbort);
				loadAbortController.abort();
				if (executingRequestId === reqId) {
					executingRequestId = null;
				}
				if (activeRequest?.id === reqId) {
					activeRequest = null;
				}
				setInteractive(false);
				resolve(token);
			};

			const setTimer = (ms: number) => {
				if (settled) {
					return;
				}
				clearTimer();
				timer = globalThis.setTimeout(() => {
					settle(null);
					safeRemoveWidget();
				}, ms);
			};

			const handleAbort = () => {
				settle(null);
				safeRemoveWidget();
			};

			activeRequest = { id: reqId, settle, setTimer };
			signal?.addEventListener("abort", handleAbort, { once: true });

			const startExecution = async () => {
				let turnstileApi: TurnstileApi;
				try {
					turnstileApi = await loadApi(loadAbortController.signal);
				} catch {
					settle(null);
					return;
				}

				if (settled || disposed || signal?.aborted || requestSeq !== reqId) {
					settle(null);
					return;
				}

				const container = options.getContainer();
				if (!container) {
					settle(null);
					return;
				}

				api = turnstileApi;
				setTimer(tokenTimeoutMs);

				const currentWidgetId = ensureWidgetRendered(
					turnstileApi,
					container,
					trimmedSiteId,
					reqId,
				);
				if (settled || !currentWidgetId) {
					settle(null);
					return;
				}

				needsResetBeforeExecute = true;
				try {
					turnstileApi.execute(currentWidgetId);
				} catch {
					settle(null);
					safeRemoveWidget();
				}
			};

			void startExecution();
		});
	};

	const reset = () => {
		const hadActiveRequest = activeRequest !== null;
		cancelActiveRequest(hadActiveRequest);
		if (widgetId === null) {
			return;
		}
		needsResetBeforeExecute = true;
		if (!safeResetWidget()) {
			safeRemoveWidget();
		}
	};

	const dispose = () => {
		if (disposed) {
			return;
		}
		disposed = true;
		requestSeq += 1;
		cancelActiveRequest(true);
		api = null;
	};

	return {
		getToken,
		reset,
		dispose,
	};
}
