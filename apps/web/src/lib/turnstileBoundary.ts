const MAX_TURNSTILE_TOKEN_LENGTH = 4096;
const TURNSTILE_TOKEN_RE = /^[\x21-\x7e]+$/;

export type TurnstileTokenResult =
	| { status: "not_required" }
	| { status: "ready"; token: string }
	| { status: "unavailable"; reason: string };

export interface TurnstileWidgetAdapter {
	getToken(siteId: string, signal?: AbortSignal): Promise<string | null>;
	reset?(): void;
}

export interface TurnstileBoundaryOptions {
	siteId?: string;
	adapter?: TurnstileWidgetAdapter;
}

export interface TurnstileBoundary {
	readonly enabled: boolean;
	readonly siteId: string | null;
	resolveToken(signal?: AbortSignal): Promise<TurnstileTokenResult>;
	reset(): void;
}

export interface MatchJoinPayload {
	nickname: string;
	turnstileToken?: string;
}

export function normalizeTurnstileSiteId(raw?: string): string | null {
	const trimmed = raw?.trim() ?? "";
	return trimmed === "" ? null : trimmed;
}

function sanitizeTurnstileToken(raw: unknown): string | null {
	if (typeof raw !== "string") {
		return null;
	}
	const trimmed = raw.trim();
	if (
		trimmed === "" ||
		trimmed.length > MAX_TURNSTILE_TOKEN_LENGTH ||
		!TURNSTILE_TOKEN_RE.test(trimmed)
	) {
		return null;
	}
	return trimmed;
}

export function createTurnstileBoundary(
	options: TurnstileBoundaryOptions = {},
): TurnstileBoundary {
	const siteId = normalizeTurnstileSiteId(options.siteId);
	const enabled = siteId !== null;
	const adapter = options.adapter;

	return {
		enabled,
		siteId,
		async resolveToken(signal?: AbortSignal): Promise<TurnstileTokenResult> {
			if (!enabled || siteId === null) {
				return { status: "not_required" };
			}
			if (signal?.aborted) {
				return { status: "unavailable", reason: "aborted" };
			}
			if (!adapter) {
				return { status: "unavailable", reason: "adapter_not_configured" };
			}
			try {
				const rawToken = await adapter.getToken(siteId, signal);
				if (signal?.aborted) {
					return { status: "unavailable", reason: "aborted" };
				}
				const token = sanitizeTurnstileToken(rawToken);
				if (!token) {
					return { status: "unavailable", reason: "invalid_token" };
				}
				return { status: "ready", token };
			} catch {
				if (signal?.aborted) {
					return { status: "unavailable", reason: "aborted" };
				}
				return { status: "unavailable", reason: "adapter_error" };
			}
		},
		reset() {
			if (!enabled) {
				return;
			}
			try {
				adapter?.reset?.();
			} catch {
				return;
			}
		},
	};
}

export function buildMatchJoinPayload(
	nickname: string,
	tokenResult?: TurnstileTokenResult,
): MatchJoinPayload {
	if (tokenResult?.status === "ready") {
		return {
			nickname,
			turnstileToken: tokenResult.token,
		};
	}
	return { nickname };
}
