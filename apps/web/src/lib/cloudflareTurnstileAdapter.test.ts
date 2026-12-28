import { afterEach, describe, expect, it, vi } from "vitest";
import {
	CLOUDFLARE_TURNSTILE_SCRIPT_URL,
	createCloudflareTurnstileAdapter,
	loadTurnstileApi,
	type TurnstileApi,
	type TurnstileDocumentLike,
	type TurnstileRenderParams,
	type TurnstileScriptElementLike,
} from "./cloudflareTurnstileAdapter";

interface FakeScriptElement extends TurnstileScriptElementLike {
	removed: boolean;
	emit(event: "load" | "error"): void;
}

function createFakeDocument(
	options: { omitHead?: boolean; throwOnAppend?: () => boolean } = {},
) {
	const scripts: FakeScriptElement[] = [];

	const createScriptElement = (): FakeScriptElement => {
		const listeners = new Map<"load" | "error", Set<() => void>>([
			["load", new Set()],
			["error", new Set()],
		]);
		const el: FakeScriptElement = {
			src: "",
			async: false,
			defer: false,
			removed: false,
			getAttribute(name) {
				return name === "src" ? el.src : null;
			},
			addEventListener(type, listener) {
				listeners.get(type)?.add(listener);
			},
			removeEventListener(type, listener) {
				listeners.get(type)?.delete(listener);
			},
			remove() {
				el.removed = true;
				const idx = scripts.indexOf(el);
				if (idx !== -1) {
					scripts.splice(idx, 1);
				}
			},
			emit(type) {
				const handlers = [...(listeners.get(type) ?? [])];
				listeners.get(type)?.clear();
				for (const handler of handlers) {
					handler();
				}
			},
		};
		return el;
	};

	const headTarget = {
		appendChild(node: TurnstileScriptElementLike) {
			if (options.throwOnAppend?.()) {
				throw new Error("appendChild blocked");
			}
			scripts.push(node as FakeScriptElement);
			return node;
		},
	};

	const doc: TurnstileDocumentLike = {
		createElement() {
			return createScriptElement();
		},
		querySelectorAll() {
			return [...scripts];
		},
		head: options.omitHead ? null : headTarget,
	};

	return {
		doc,
		scripts,
		createScriptElement,
		attachHead() {
			doc.head = headTarget;
		},
	};
}

interface FakeTurnstileHarness {
	api: TurnstileApi;
	renderCalls: Array<{
		widgetId: string | undefined;
		container: unknown;
		params: TurnstileRenderParams;
	}>;
	executeCalls: string[];
	resetCalls: Array<string | undefined>;
	removeCalls: string[];
	latestParams(): TurnstileRenderParams;
	paramsAt(index: number): TurnstileRenderParams;
}

function createFakeTurnstileApi(
	options: {
		onRender?: (
			container: unknown,
			params: TurnstileRenderParams,
			callIndex: number,
		) => string | undefined;
		onExecute?: (
			widgetId: string,
			params: TurnstileRenderParams,
			callIndex: number,
		) => void;
		onReset?: (widgetId: string | undefined, callIndex: number) => void;
	} = {},
): FakeTurnstileHarness {
	const renderCalls: Array<{
		widgetId: string | undefined;
		container: unknown;
		params: TurnstileRenderParams;
	}> = [];
	const executeCalls: string[] = [];
	const resetCalls: Array<string | undefined> = [];
	const removeCalls: string[] = [];
	let widgetSeq = 0;

	const api: TurnstileApi = {
		render(container, params) {
			const callIndex = renderCalls.length;
			let widgetId: string | undefined;
			if (options.onRender) {
				widgetId = options.onRender(container, params, callIndex);
			} else {
				widgetSeq += 1;
				widgetId = `widget-${widgetSeq}`;
			}
			renderCalls.push({ widgetId, container, params });
			return widgetId;
		},
		execute(widgetId) {
			const callIndex = executeCalls.length;
			executeCalls.push(widgetId);
			const matched = [...renderCalls]
				.reverse()
				.find((entry) => entry.widgetId === widgetId);
			if (matched) {
				options.onExecute?.(widgetId, matched.params, callIndex);
			}
		},
		reset(widgetId) {
			const callIndex = resetCalls.length;
			resetCalls.push(widgetId);
			options.onReset?.(widgetId, callIndex);
		},
		remove(widgetId) {
			removeCalls.push(widgetId);
		},
	};

	return {
		api,
		renderCalls,
		executeCalls,
		resetCalls,
		removeCalls,
		latestParams() {
			const latest = renderCalls.at(-1);
			if (!latest) {
				throw new Error("render has not been called");
			}
			return latest.params;
		},
		paramsAt(index: number) {
			const entry = renderCalls[index];
			if (!entry) {
				throw new Error(`render call ${index} not found`);
			}
			return entry.params;
		},
	};
}

afterEach(() => {
	vi.useRealTimers();
});

describe("loadTurnstileApi", () => {
	it("reuses existing window.turnstile without inserting a script element", async () => {
		const { api } = createFakeTurnstileApi();
		const { doc, scripts } = createFakeDocument();

		const loaded = await loadTurnstileApi({
			getWindow: () => ({ turnstile: api }),
			getDocument: () => doc,
		});

		expect(loaded).toBe(api);
		expect(scripts).toHaveLength(0);
	});

	it("injects the explicit Turnstile script once for concurrent callers and resolves when loaded", async () => {
		const { api } = createFakeTurnstileApi();
		const { doc, scripts } = createFakeDocument();
		const fakeWindow: { turnstile?: TurnstileApi } = {};

		const first = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});
		const second = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});

		expect(scripts).toHaveLength(1);
		expect(scripts[0]?.src).toBe(CLOUDFLARE_TURNSTILE_SCRIPT_URL);
		expect(scripts[0]?.async).toBe(true);
		expect(scripts[0]?.defer).toBe(true);

		fakeWindow.turnstile = api;
		scripts[0]?.emit("load");

		const [api1, api2] = await Promise.all([first, second]);
		expect(api1).toBe(api);
		expect(api2).toBe(api);
	});

	it("reuses an existing matching script tag and replaces a stale broken tag after timeout", async () => {
		vi.useFakeTimers();
		const { api } = createFakeTurnstileApi();
		const { doc, scripts, createScriptElement } = createFakeDocument();
		const fakeWindow: { turnstile?: TurnstileApi } = {};

		const existing = createScriptElement();
		existing.src = CLOUDFLARE_TURNSTILE_SCRIPT_URL;
		scripts.push(existing);

		const reusedAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
			timeoutMs: 1000,
		});
		expect(scripts).toHaveLength(1);
		const timeoutExpectation =
			expect(reusedAttempt).rejects.toThrow(/timed out/);
		await vi.advanceTimersByTimeAsync(1000);
		await timeoutExpectation;
		expect(existing.removed).toBe(true);
		expect(scripts).toHaveLength(0);

		const recoveryAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});
		expect(scripts).toHaveLength(1);
		fakeWindow.turnstile = api;
		scripts[0]?.emit("load");
		await expect(recoveryAttempt).resolves.toBe(api);
	});

	it("does not cache synchronous failures (missing head or appendChild throw) and allows subsequent retry", async () => {
		const { api } = createFakeTurnstileApi();
		const fakeWindow: { turnstile?: TurnstileApi } = {};

		const noHeadEnv = createFakeDocument({ omitHead: true });
		await expect(
			loadTurnstileApi({
				getWindow: () => fakeWindow,
				getDocument: () => noHeadEnv.doc,
			}),
		).rejects.toThrow(/mount point/);

		noHeadEnv.attachHead();
		const afterHeadRetry = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => noHeadEnv.doc,
		});
		expect(noHeadEnv.scripts).toHaveLength(1);
		fakeWindow.turnstile = api;
		noHeadEnv.scripts[0]?.emit("load");
		await expect(afterHeadRetry).resolves.toBe(api);

		const appendWindow: { turnstile?: TurnstileApi } = {};
		let shouldFailAppend = true;
		const appendEnv = createFakeDocument({
			throwOnAppend: () => shouldFailAppend,
		});
		await expect(
			loadTurnstileApi({
				getWindow: () => appendWindow,
				getDocument: () => appendEnv.doc,
			}),
		).rejects.toThrow(/append/);

		shouldFailAppend = false;
		const appendRetry = loadTurnstileApi({
			getWindow: () => appendWindow,
			getDocument: () => appendEnv.doc,
		});
		expect(appendEnv.scripts).toHaveLength(1);
		appendWindow.turnstile = api;
		appendEnv.scripts[0]?.emit("load");
		await expect(appendRetry).resolves.toBe(api);
	});

	it("fails closed on script error, missing global API, or timeout and allows retry after cleanup", async () => {
		vi.useFakeTimers();
		const { api } = createFakeTurnstileApi();
		const { doc, scripts } = createFakeDocument();
		const fakeWindow: { turnstile?: TurnstileApi } = {};

		const errorAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});
		expect(scripts).toHaveLength(1);
		const failedScript = scripts[0];
		failedScript?.emit("error");
		await expect(errorAttempt).rejects.toThrow(/failed to load/);
		expect(failedScript?.removed).toBe(true);
		expect(scripts).toHaveLength(0);

		const missingApiAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});
		expect(scripts).toHaveLength(1);
		scripts[0]?.emit("load");
		await expect(missingApiAttempt).rejects.toThrow(/missing after script/);
		expect(scripts).toHaveLength(0);

		const timeoutAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
			timeoutMs: 2500,
		});
		expect(scripts).toHaveLength(1);
		const timeoutAssertion =
			expect(timeoutAttempt).rejects.toThrow(/timed out/);
		await vi.advanceTimersByTimeAsync(2500);
		await timeoutAssertion;
		expect(scripts).toHaveLength(0);

		const retryAttempt = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});
		expect(scripts).toHaveLength(1);
		fakeWindow.turnstile = api;
		scripts[0]?.emit("load");
		await expect(retryAttempt).resolves.toBe(api);
	});

	it("aborts only the aborted caller while allowing other callers on the shared load to succeed", async () => {
		const { api } = createFakeTurnstileApi();
		const { doc, scripts } = createFakeDocument();
		const fakeWindow: { turnstile?: TurnstileApi } = {};
		const controller = new AbortController();

		const abortedCaller = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
			signal: controller.signal,
		});
		const liveCaller = loadTurnstileApi({
			getWindow: () => fakeWindow,
			getDocument: () => doc,
		});

		controller.abort();
		await expect(abortedCaller).rejects.toThrow(/aborted/);

		fakeWindow.turnstile = api;
		scripts[0]?.emit("load");
		await expect(liveCaller).resolves.toBe(api);
	});
});

describe("createCloudflareTurnstileAdapter", () => {
	it("renders with explicit interaction-only config, executes for a token, and acquires fresh tokens after reset", async () => {
		const container = { tagName: "DIV" };
		let tokenCount = 0;
		const harness = createFakeTurnstileApi({
			onExecute(_widgetId, params) {
				tokenCount += 1;
				params.callback?.(`cf-token-${tokenCount}`);
			},
		});
		const loadApi = vi.fn(async () => harness.api);

		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi,
		});

		const firstToken = await adapter.getToken("0x4AAAAAAA-site");
		expect(firstToken).toBe("cf-token-1");
		expect(harness.renderCalls).toHaveLength(1);
		expect(harness.renderCalls[0]?.container).toBe(container);
		expect(harness.renderCalls[0]?.params.sitekey).toBe("0x4AAAAAAA-site");
		expect(harness.renderCalls[0]?.params.execution).toBe("execute");
		expect(harness.renderCalls[0]?.params.appearance).toBe("interaction-only");
		expect(harness.executeCalls).toEqual(["widget-1"]);

		adapter.reset?.();
		expect(harness.resetCalls).toEqual(["widget-1"]);

		const secondToken = await adapter.getToken("0x4AAAAAAA-site");
		expect(secondToken).toBe("cf-token-2");
		expect(harness.renderCalls).toHaveLength(1);
		expect(harness.resetCalls).toEqual(["widget-1"]);
		expect(harness.executeCalls).toEqual(["widget-1", "widget-1"]);

		const thirdToken = await adapter.getToken("0x4AAAAAAA-site");
		expect(thirdToken).toBe("cf-token-3");
		expect(harness.resetCalls).toEqual(["widget-1", "widget-1"]);
	});

	it("fails closed on error, expired, timeout, unsupported, and blank callbacks and recovers cleanly on next attempt", async () => {
		const container = { tagName: "DIV" };
		const harness = createFakeTurnstileApi();
		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => harness.api,
		});

		const errorPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		const errorHandled = harness.latestParams()["error-callback"]?.("110200");
		expect(errorHandled).toBe(true);
		expect(await errorPromise).toBeNull();

		const expiredPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["expired-callback"]?.();
		expect(await expiredPromise).toBeNull();

		const timeoutCbPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["timeout-callback"]?.();
		expect(await timeoutCbPromise).toBeNull();

		const unsupportedPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["unsupported-callback"]?.();
		expect(await unsupportedPromise).toBeNull();

		const blankTokenPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams().callback?.("   ");
		expect(await blankTokenPromise).toBeNull();

		const retryPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams().callback?.("recovered-token");
		expect(await retryPromise).toBe("recovered-token");
		expect(harness.removeCalls).toHaveLength(5);
	});

	it("toggles interactive state, extends timeout during interactive challenges, and times out cleanly", async () => {
		vi.useFakeTimers();
		const container = { tagName: "DIV" };
		const harness = createFakeTurnstileApi();
		const interactiveStates: boolean[] = [];
		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => harness.api,
			tokenTimeoutMs: 1000,
			interactiveTimeoutMs: 5000,
			onInteractiveChange: (next) => interactiveStates.push(next),
		});

		const tokenPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["before-interactive-callback"]?.();
		expect(interactiveStates).toEqual([true]);

		await vi.advanceTimersByTimeAsync(2000);
		harness.latestParams()["after-interactive-callback"]?.();
		expect(interactiveStates).toEqual([true, false]);

		harness.latestParams().callback?.("interactive-ok-token");
		expect(await tokenPromise).toBe("interactive-ok-token");

		const interactiveTimeoutPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["before-interactive-callback"]?.();
		await vi.advanceTimersByTimeAsync(5000);
		expect(await interactiveTimeoutPromise).toBeNull();
		expect(interactiveStates).toEqual([true, false, true, false]);

		const afterInteractiveTimeoutPromise = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["before-interactive-callback"]?.();
		harness.latestParams()["after-interactive-callback"]?.();
		await vi.advanceTimersByTimeAsync(1000);
		expect(await afterInteractiveTimeoutPromise).toBeNull();
	});

	it("handles AbortSignal cancellation and blocks stale callbacks from old widget instances", async () => {
		const container = { tagName: "DIV" };
		const harness = createFakeTurnstileApi();
		const secondLoad: { resolve: ((api: TurnstileApi) => void) | null } = {
			resolve: null,
		};
		let loadCallCount = 0;

		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: () => {
				loadCallCount += 1;
				if (loadCallCount === 1) {
					return Promise.resolve(harness.api);
				}
				return new Promise<TurnstileApi>((resolve) => {
					secondLoad.resolve = resolve;
				});
			},
		});

		const abortController = new AbortController();
		const abortedPromise = adapter.getToken(
			"0x4AAAAAAA-site",
			abortController.signal,
		);
		await Promise.resolve();
		const firstParams = harness.paramsAt(0);
		abortController.abort();
		expect(await abortedPromise).toBeNull();
		expect(harness.removeCalls).toEqual(["widget-1"]);

		const secondPromise = adapter.getToken("0x4AAAAAAA-site");
		firstParams.callback?.("stale-aborted-token-during-load");

		secondLoad.resolve?.(harness.api);
		await Promise.resolve();
		await Promise.resolve();
		// Even after the second widget starts executing, a delayed callback from widget-1 must be ignored.
		firstParams.callback?.("stale-aborted-token-after-execute");
		harness.latestParams().callback?.("fresh-second-token");
		expect(await secondPromise).toBe("fresh-second-token");
	});

	it("handles render/execute/reset failures, synchronous render error callbacks, and container or siteId changes", async () => {
		let container: unknown = { id: "c1" };
		let renderStep = 0;
		let throwOnExecuteOnce = false;
		let throwOnResetOnce = false;
		const harness = createFakeTurnstileApi({
			onRender(_c, params) {
				renderStep += 1;
				if (renderStep === 1) {
					throw new Error("render boom");
				}
				if (renderStep === 2) {
					return undefined;
				}
				if (renderStep === 3) {
					params["error-callback"]?.("sync-render-error");
					return "widget-sync-err";
				}
				return `widget-ok-${renderStep}`;
			},
			onExecute(_widgetId, params) {
				if (throwOnExecuteOnce) {
					throwOnExecuteOnce = false;
					throw new Error("execute boom");
				}
				params.callback?.(`tok-${renderStep}`);
			},
			onReset() {
				if (throwOnResetOnce) {
					throwOnResetOnce = false;
					throw new Error("reset boom");
				}
			},
		});

		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => harness.api,
		});

		expect(await adapter.getToken("0x4AAAAAAA-site")).toBeNull();
		expect(await adapter.getToken("0x4AAAAAAA-site")).toBeNull();
		expect(await adapter.getToken("0x4AAAAAAA-site")).toBeNull();
		expect(harness.removeCalls).toContain("widget-sync-err");

		throwOnExecuteOnce = true;
		expect(await adapter.getToken("0x4AAAAAAA-site")).toBeNull();
		expect(harness.removeCalls).toContain("widget-ok-4");

		expect(await adapter.getToken("0x4AAAAAAA-site")).toBe("tok-5");

		throwOnResetOnce = true;
		expect(await adapter.getToken("0x4AAAAAAA-site")).toBe("tok-6");
		expect(harness.removeCalls).toContain("widget-ok-5");

		container = { id: "c2" };
		expect(await adapter.getToken("0x4AAAAAAA-site")).toBe("tok-7");
		expect(harness.removeCalls).toContain("widget-ok-6");

		expect(await adapter.getToken("0x4AAAAAAA-other-site")).toBe("tok-8");
		expect(harness.removeCalls).toContain("widget-ok-7");
	});

	it("supersedes an in-flight getToken call cleanly without signal and fails closed on missing container or load errors", async () => {
		let container: unknown = null;
		const harness = createFakeTurnstileApi();
		const failingAdapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => {
				throw new Error("network down");
			},
		});

		expect(await failingAdapter.getToken("0x4AAAAAAA-site")).toBeNull();
		container = { tagName: "DIV" };
		expect(await failingAdapter.getToken("0x4AAAAAAA-site")).toBeNull();

		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => harness.api,
		});

		const first = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		const firstParams = harness.paramsAt(0);
		const second = adapter.getToken("0x4AAAAAAA-site");
		expect(await first).toBeNull();
		expect(harness.removeCalls).toEqual(["widget-1"]);

		await Promise.resolve();
		firstParams.callback?.("stale-first-token");
		harness.latestParams().callback?.("winner-token");
		expect(await second).toBe("winner-token");
	});

	it("removes the widget on dispose and refuses subsequent getToken calls", async () => {
		const container = { tagName: "DIV" };
		const harness = createFakeTurnstileApi();
		const interactiveStates: boolean[] = [];
		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => container,
			loadApi: async () => harness.api,
			onInteractiveChange: (next) => interactiveStates.push(next),
		});

		const pending = adapter.getToken("0x4AAAAAAA-site");
		await Promise.resolve();
		harness.latestParams()["before-interactive-callback"]?.();
		expect(interactiveStates).toEqual([true]);

		adapter.dispose();
		expect(await pending).toBeNull();
		expect(harness.removeCalls).toEqual(["widget-1"]);
		expect(interactiveStates).toEqual([true, false]);

		expect(await adapter.getToken("0x4AAAAAAA-site")).toBeNull();
		expect(harness.executeCalls).toEqual(["widget-1"]);
	});
});
