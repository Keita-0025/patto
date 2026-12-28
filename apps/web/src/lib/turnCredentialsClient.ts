import type { IceServerConfig } from "../domain/protocol";

export const TURN_CREDENTIALS_PATH = "/api/turn-credentials";
export const MIN_TURN_TTL_SECONDS = 60;
export const MAX_TURN_TTL_SECONDS = 600;
export const DEFAULT_TURN_CREDENTIALS_TIMEOUT_MS = 5000;

export type TurnCredentialsMode = "auto" | "http" | "ws";

export interface TurnIceServer extends IceServerConfig {
	urls: string | string[];
	username: string;
	credential: string;
}

export interface TurnCredentials {
	iceServers: TurnIceServer[];
	ttlSeconds: number;
}

export interface TurnCredentialsRequest {
	roomId: string;
	userId: string;
	signal?: AbortSignal;
	timeoutMs?: number;
}

export type TurnCredentialsErrorCode =
	| "aborted"
	| "timeout"
	| "network"
	| "http_error"
	| "invalid_request"
	| "invalid_response";

export class TurnCredentialsError extends Error {
	readonly code: TurnCredentialsErrorCode;
	readonly status?: number;

	constructor(
		code: TurnCredentialsErrorCode,
		message: string,
		status?: number,
	) {
		super(message);
		this.name = "TurnCredentialsError";
		this.code = code;
		this.status = status;
	}
}

export interface TurnCredentialsClientOptions {
	apiBaseUrl?: string;
	timeoutMs?: number;
	fetchImpl?: typeof fetch;
}

export interface TurnCredentialsClient {
	fetchCredentials(request: TurnCredentialsRequest): Promise<TurnCredentials>;
}

const PRINTABLE_ASCII_NO_SPACE_RE = /^[\x21-\x7e]+$/;
const TURN_TRANSPORT_QUERY_RE = /^transport=(?:udp|tcp)$/i;
const HOSTNAME_OR_IPV4_RE =
	/^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$/;

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

function getOwn(record: Record<string, unknown>, key: string): unknown {
	return Object.hasOwn(record, key) ? record[key] : undefined;
}

function isValidPortString(portRaw: string): boolean {
	if (!/^[1-9]\d{0,4}$/.test(portRaw)) {
		return false;
	}
	const port = Number(portRaw);
	return port >= 1 && port <= 65535;
}

function isValidIpv6Literal(bracketed: string): boolean {
	if (bracketed.includes("%")) {
		return false;
	}
	try {
		const parsed = new URL(`https://${bracketed}`);
		return (
			parsed.hostname.startsWith("[") &&
			parsed.hostname.endsWith("]") &&
			parsed.port === ""
		);
	} catch {
		return false;
	}
}

// RFC 7065: turn/turns ":" host [ ":" port ] [ "?transport=" ("udp" | "tcp") ]
export function validateTurnServerUrl(raw: unknown): string {
	if (typeof raw !== "string") {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN server URL must be a string",
		);
	}
	const trimmed = raw.trim();
	if (
		trimmed === "" ||
		!PRINTABLE_ASCII_NO_SPACE_RE.test(trimmed) ||
		/[/@#\\]/.test(trimmed)
	) {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN server URL contains disallowed characters",
		);
	}
	const lower = trimmed.toLowerCase();
	const prefix = lower.startsWith("turns:")
		? "turns:"
		: lower.startsWith("turn:")
			? "turn:"
			: null;
	if (!prefix) {
		throw new TurnCredentialsError(
			"invalid_response",
			"Only TURN relay schemes are allowed",
		);
	}

	const rest = trimmed.slice(prefix.length);
	const questionIdx = rest.indexOf("?");
	let hostPart = rest;
	if (questionIdx !== -1) {
		hostPart = rest.slice(0, questionIdx);
		const query = rest.slice(questionIdx + 1);
		if (!TURN_TRANSPORT_QUERY_RE.test(query)) {
			throw new TurnCredentialsError(
				"invalid_response",
				"TURN server query must be transport=udp or transport=tcp",
			);
		}
	}

	if (hostPart.startsWith("[")) {
		const closeIdx = hostPart.indexOf("]");
		if (closeIdx <= 1) {
			throw new TurnCredentialsError(
				"invalid_response",
				"TURN server IPv6 host is invalid",
			);
		}
		const bracketedHost = hostPart.slice(0, closeIdx + 1);
		if (!isValidIpv6Literal(bracketedHost)) {
			throw new TurnCredentialsError(
				"invalid_response",
				"TURN server IPv6 host is invalid",
			);
		}
		const afterBracket = hostPart.slice(closeIdx + 1);
		if (afterBracket !== "") {
			if (!afterBracket.startsWith(":")) {
				throw new TurnCredentialsError(
					"invalid_response",
					"TURN server IPv6 port format is invalid",
				);
			}
			const portPart = afterBracket.slice(1);
			if (!isValidPortString(portPart)) {
				throw new TurnCredentialsError(
					"invalid_response",
					"TURN server port is invalid",
				);
			}
		}
		return trimmed;
	}

	const colonIdx = hostPart.indexOf(":");
	let host = hostPart;
	if (colonIdx !== -1) {
		host = hostPart.slice(0, colonIdx);
		const portPart = hostPart.slice(colonIdx + 1);
		if (!isValidPortString(portPart)) {
			throw new TurnCredentialsError(
				"invalid_response",
				"TURN server port is invalid",
			);
		}
	}
	if (host === "" || !HOSTNAME_OR_IPV4_RE.test(host)) {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN server host is invalid",
		);
	}
	return trimmed;
}

export function buildTurnCredentialsUrl(apiBaseUrl?: string): string {
	const trimmed = apiBaseUrl?.trim() ?? "";
	if (trimmed === "") {
		return TURN_CREDENTIALS_PATH;
	}
	if (trimmed.includes("?") || trimmed.includes("#")) {
		throw new TurnCredentialsError(
			"invalid_request",
			"API base URL must not contain query or hash",
		);
	}
	let parsed: URL;
	try {
		parsed = new URL(trimmed);
	} catch {
		throw new TurnCredentialsError(
			"invalid_request",
			"Invalid API base URL configuration",
		);
	}
	if (parsed.protocol !== "https:" && parsed.protocol !== "http:") {
		throw new TurnCredentialsError(
			"invalid_request",
			"API base URL must use http or https",
		);
	}
	if (parsed.username !== "" || parsed.password !== "") {
		throw new TurnCredentialsError(
			"invalid_request",
			"API base URL must not contain credentials",
		);
	}
	const basePath = parsed.pathname.replace(/\/+$/, "");
	const fullPath = basePath.endsWith(TURN_CREDENTIALS_PATH)
		? basePath
		: `${basePath}${TURN_CREDENTIALS_PATH}`;
	return `${parsed.origin}${fullPath}`;
}

export function resolveTurnCredentialsMode(raw?: string): TurnCredentialsMode {
	const normalized = raw?.trim().toLowerCase();
	if (normalized === "http") {
		return "http";
	}
	if (normalized === "ws") {
		return "ws";
	}
	return "auto";
}

export function parseTurnCredentialsResponse(raw: unknown): TurnCredentials {
	if (!isRecord(raw)) {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN credentials response must be an object",
		);
	}

	const ttlSeconds = getOwn(raw, "ttlSeconds");
	if (
		typeof ttlSeconds !== "number" ||
		!Number.isInteger(ttlSeconds) ||
		ttlSeconds < MIN_TURN_TTL_SECONDS ||
		ttlSeconds > MAX_TURN_TTL_SECONDS
	) {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN credentials TTL is out of allowed range",
		);
	}

	const rawServers = getOwn(raw, "iceServers");
	if (!Array.isArray(rawServers) || rawServers.length === 0) {
		throw new TurnCredentialsError(
			"invalid_response",
			"TURN credentials must include at least one ICE server",
		);
	}

	const iceServers: TurnIceServer[] = [];
	for (let i = 0; i < rawServers.length; i += 1) {
		if (!Object.hasOwn(rawServers, i)) {
			throw new TurnCredentialsError(
				"invalid_response",
				"ICE server list must not be sparse",
			);
		}
		const item = rawServers[i];
		if (!isRecord(item)) {
			throw new TurnCredentialsError(
				"invalid_response",
				"ICE server entry must be an object",
			);
		}

		const urlsRaw = getOwn(item, "urls");
		let urls: string | string[];
		if (typeof urlsRaw === "string") {
			urls = validateTurnServerUrl(urlsRaw);
		} else if (Array.isArray(urlsRaw) && urlsRaw.length > 0) {
			const validated: string[] = [];
			for (let j = 0; j < urlsRaw.length; j += 1) {
				if (!Object.hasOwn(urlsRaw, j)) {
					throw new TurnCredentialsError(
						"invalid_response",
						"ICE server urls list must not be sparse",
					);
				}
				validated.push(validateTurnServerUrl(urlsRaw[j]));
			}
			urls = validated;
		} else {
			throw new TurnCredentialsError(
				"invalid_response",
				"ICE server urls must be a non-empty TURN URL or list",
			);
		}

		const username = getOwn(item, "username");
		if (typeof username !== "string" || username.trim() === "") {
			throw new TurnCredentialsError(
				"invalid_response",
				"ICE server username is required",
			);
		}

		const credential = getOwn(item, "credential");
		if (typeof credential !== "string" || credential.trim() === "") {
			throw new TurnCredentialsError(
				"invalid_response",
				"ICE server credential is required",
			);
		}

		iceServers.push({
			urls,
			username,
			credential,
		});
	}

	return {
		iceServers,
		ttlSeconds,
	};
}

export function describeTurnCredentialsError(err: unknown): string {
	if (err instanceof TurnCredentialsError && err.code === "timeout") {
		return "通話サーバーの準備がタイムアウトしました。チャットはそのまま続けられます。";
	}
	return "通話サーバーの準備に失敗しました。チャットはそのまま続けられます。";
}

async function readJsonWithAbort(
	response: Response,
	signal: AbortSignal,
): Promise<unknown> {
	if (signal.aborted) {
		throw new DOMException("Aborted", "AbortError");
	}
	const jsonPromise = response.json();
	// Prevent unhandled rejection if abort wins the race before json() settles.
	jsonPromise.catch(() => {});

	let onAbort: (() => void) | null = null;
	const abortPromise = new Promise<never>((_resolve, reject) => {
		onAbort = () => {
			reject(new DOMException("Aborted", "AbortError"));
		};
		signal.addEventListener("abort", onAbort, { once: true });
	});

	try {
		return await Promise.race([jsonPromise, abortPromise]);
	} finally {
		if (onAbort) {
			signal.removeEventListener("abort", onAbort);
		}
	}
}

export function createTurnCredentialsClient(
	options: TurnCredentialsClientOptions = {},
): TurnCredentialsClient {
	const defaultTimeoutMs =
		options.timeoutMs ?? DEFAULT_TURN_CREDENTIALS_TIMEOUT_MS;

	return {
		async fetchCredentials(
			request: TurnCredentialsRequest,
		): Promise<TurnCredentials> {
			const roomId = request.roomId.trim();
			const userId = request.userId.trim();
			if (roomId === "" || userId === "") {
				throw new TurnCredentialsError(
					"invalid_request",
					"roomId and userId are required",
				);
			}

			const timeoutMs = request.timeoutMs ?? defaultTimeoutMs;
			if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) {
				throw new TurnCredentialsError(
					"invalid_request",
					"timeoutMs must be a positive finite number",
				);
			}

			if (request.signal?.aborted) {
				throw new TurnCredentialsError(
					"aborted",
					"TURN credentials request was aborted",
				);
			}

			const customFetch = options.fetchImpl;
			if (!customFetch && typeof globalThis.fetch !== "function") {
				throw new TurnCredentialsError("network", "Fetch API is not available");
			}

			const endpoint = buildTurnCredentialsUrl(options.apiBaseUrl);
			const abortController = new AbortController();
			let timedOut = false;

			const timerId = globalThis.setTimeout(() => {
				if (abortController.signal.aborted) {
					return;
				}
				timedOut = true;
				abortController.abort();
			}, timeoutMs);

			const onExternalAbort = () => {
				globalThis.clearTimeout(timerId);
				abortController.abort();
			};
			request.signal?.addEventListener("abort", onExternalAbort, {
				once: true,
			});

			try {
				const fetchInit: RequestInit = {
					method: "POST",
					headers: {
						"Content-Type": "application/json",
						Accept: "application/json",
					},
					body: JSON.stringify({ roomId, userId }),
					cache: "no-store",
					credentials: "omit",
					signal: abortController.signal,
				};

				let response: Response;
				try {
					response = customFetch
						? await customFetch(endpoint, fetchInit)
						: await globalThis.fetch(endpoint, fetchInit);
				} catch {
					if (timedOut) {
						throw new TurnCredentialsError(
							"timeout",
							"TURN credentials request timed out",
						);
					}
					if (request.signal?.aborted || abortController.signal.aborted) {
						throw new TurnCredentialsError(
							"aborted",
							"TURN credentials request was aborted",
						);
					}
					throw new TurnCredentialsError(
						"network",
						"Failed to reach TURN credentials endpoint",
					);
				}

				if (timedOut) {
					throw new TurnCredentialsError(
						"timeout",
						"TURN credentials request timed out",
					);
				}
				if (request.signal?.aborted || abortController.signal.aborted) {
					throw new TurnCredentialsError(
						"aborted",
						"TURN credentials request was aborted",
					);
				}

				if (!response.ok) {
					try {
						void response.body?.cancel().catch(() => {});
					} catch {}
					abortController.abort();
					throw new TurnCredentialsError(
						"http_error",
						`TURN credentials endpoint returned HTTP ${response.status}`,
						response.status,
					);
				}

				let body: unknown;
				try {
					body = await readJsonWithAbort(response, abortController.signal);
				} catch {
					if (timedOut) {
						throw new TurnCredentialsError(
							"timeout",
							"TURN credentials response timed out",
						);
					}
					if (request.signal?.aborted || abortController.signal.aborted) {
						throw new TurnCredentialsError(
							"aborted",
							"TURN credentials request was aborted",
						);
					}
					throw new TurnCredentialsError(
						"invalid_response",
						"TURN credentials response was not valid JSON",
					);
				}

				if (timedOut) {
					throw new TurnCredentialsError(
						"timeout",
						"TURN credentials response timed out",
					);
				}
				if (request.signal?.aborted || abortController.signal.aborted) {
					throw new TurnCredentialsError(
						"aborted",
						"TURN credentials request was aborted",
					);
				}

				return parseTurnCredentialsResponse(body);
			} finally {
				globalThis.clearTimeout(timerId);
				request.signal?.removeEventListener("abort", onExternalAbort);
			}
		},
	};
}
