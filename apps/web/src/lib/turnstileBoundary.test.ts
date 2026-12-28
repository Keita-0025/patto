import { describe, expect, it } from "vitest";
import {
	buildMatchJoinPayload,
	createTurnstileBoundary,
	normalizeTurnstileSiteId,
} from "./turnstileBoundary";

describe("turnstileBoundary", () => {
	it("operates as a noop when siteId is unset and omits turnstileToken from match.join payload", async () => {
		let adapterCalled = false;
		let resetCalled = false;

		const boundary = createTurnstileBoundary({
			siteId: "   ",
			adapter: {
				async getToken() {
					adapterCalled = true;
					return "should-not-be-used";
				},
				reset() {
					resetCalled = true;
				},
			},
		});

		expect(normalizeTurnstileSiteId(undefined)).toBeNull();
		expect(boundary.enabled).toBe(false);
		expect(boundary.siteId).toBeNull();

		const result = await boundary.resolveToken();
		expect(result).toEqual({ status: "not_required" });
		expect(adapterCalled).toBe(false);

		const payload = buildMatchJoinPayload("アリス", result);
		expect(payload).toEqual({ nickname: "アリス" });
		expect("turnstileToken" in payload).toBe(false);

		boundary.reset();
		expect(resetCalled).toBe(false);
	});

	it("attaches validated token from configured adapter to match.join payload and supports reset", async () => {
		let receivedSiteId = "";
		let resetCount = 0;

		const boundary = createTurnstileBoundary({
			siteId: " 0x4AAAAAAA-test-site ",
			adapter: {
				async getToken(siteId) {
					receivedSiteId = siteId;
					return "  cf-turnstile-response-token-123  ";
				},
				reset() {
					resetCount += 1;
				},
			},
		});

		expect(boundary.enabled).toBe(true);
		expect(boundary.siteId).toBe("0x4AAAAAAA-test-site");

		const result = await boundary.resolveToken();
		expect(receivedSiteId).toBe("0x4AAAAAAA-test-site");
		expect(result).toEqual({
			status: "ready",
			token: "cf-turnstile-response-token-123",
		});
		expect(buildMatchJoinPayload("ボブ", result)).toEqual({
			nickname: "ボブ",
			turnstileToken: "cf-turnstile-response-token-123",
		});

		boundary.reset();
		expect(resetCount).toBe(1);
	});

	it("fails closed when siteId is configured without an adapter, on invalid tokens, errors, or abort", async () => {
		const noAdapter = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
		});
		expect(noAdapter.enabled).toBe(true);
		expect(await noAdapter.resolveToken()).toEqual({
			status: "unavailable",
			reason: "adapter_not_configured",
		});

		const emptyTokenBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
			adapter: {
				async getToken() {
					return "   ";
				},
			},
		});
		expect(await emptyTokenBoundary.resolveToken()).toEqual({
			status: "unavailable",
			reason: "invalid_token",
		});

		const controlCharBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
			adapter: {
				async getToken() {
					return "bad\ntoken";
				},
			},
		});
		expect(await controlCharBoundary.resolveToken()).toEqual({
			status: "unavailable",
			reason: "invalid_token",
		});

		const whitespaceTokenBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
			adapter: {
				async getToken() {
					return "bad token";
				},
				reset() {
					throw new Error("reset failed");
				},
			},
		});
		expect(await whitespaceTokenBoundary.resolveToken()).toEqual({
			status: "unavailable",
			reason: "invalid_token",
		});
		expect(() => whitespaceTokenBoundary.reset()).not.toThrow();

		const throwingBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
			adapter: {
				async getToken() {
					throw new Error("internal widget error");
				},
			},
		});
		expect(await throwingBoundary.resolveToken()).toEqual({
			status: "unavailable",
			reason: "adapter_error",
		});

		let calledWhenAborted = false;
		const abortBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-prod-site",
			adapter: {
				async getToken() {
					calledWhenAborted = true;
					return "token";
				},
			},
		});
		const abortController = new AbortController();
		abortController.abort();
		expect(await abortBoundary.resolveToken(abortController.signal)).toEqual({
			status: "unavailable",
			reason: "aborted",
		});
		expect(calledWhenAborted).toBe(false);
	});
});
