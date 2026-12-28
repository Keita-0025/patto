import { describe, expect, it } from "vitest";
import {
	dispatchMatchJoinWithTurnstile,
	resolveAppTurnstileBoundary,
} from "./App";
import type { ClientEvent } from "./domain/protocol";
import { createTurnstileBoundary } from "./lib/turnstileBoundary";

describe("App Turnstile boundary initialization and match.join dispatch", () => {
	it("runs as no-op when siteId is unset even if an adapter is injected", () => {
		let adapterCalled = false;
		const turnstile = resolveAppTurnstileBoundary({
			siteId: "",
			turnstileAdapter: {
				async getToken() {
					adapterCalled = true;
					return "unused-token";
				},
			},
		});

		const sent: ClientEvent[] = [];
		const errors: string[] = [];
		let transitions = 0;

		const pending = dispatchMatchJoinWithTurnstile(
			"アリス",
			{
				turnstile,
				isConnected: () => true,
				beginRoomTransition: () => {
					transitions += 1;
				},
				sendEvent: (event) => sent.push(event),
				onVerificationFailed: (msg) => errors.push(msg),
			},
			new AbortController().signal,
			() => true,
		);

		expect(pending).toBeNull();
		expect(adapterCalled).toBe(false);
		expect(transitions).toBe(1);
		expect(errors).toHaveLength(0);
		expect(sent).toEqual([
			{ type: "match.join", payload: { nickname: "アリス" } },
		]);
	});

	it("resolves token via injected turnstileAdapter when siteId is configured", async () => {
		let receivedSiteId = "";
		let resetCount = 0;
		const turnstile = resolveAppTurnstileBoundary({
			siteId: "0x4AAAAAAA-live-site",
			turnstileAdapter: {
				async getToken(siteId) {
					receivedSiteId = siteId;
					return "cf-live-token-xyz";
				},
				reset() {
					resetCount += 1;
				},
			},
		});

		const sent: ClientEvent[] = [];
		const errors: string[] = [];
		let transitions = 0;

		const pending = dispatchMatchJoinWithTurnstile(
			"ボブ",
			{
				turnstile,
				isConnected: () => true,
				beginRoomTransition: () => {
					transitions += 1;
				},
				sendEvent: (event) => sent.push(event),
				onVerificationFailed: (msg) => errors.push(msg),
			},
			new AbortController().signal,
			() => true,
		);

		expect(pending).not.toBeNull();
		await pending;

		expect(receivedSiteId).toBe("0x4AAAAAAA-live-site");
		expect(transitions).toBe(1);
		expect(resetCount).toBe(1);
		expect(errors).toHaveLength(0);
		expect(sent).toEqual([
			{
				type: "match.join",
				payload: { nickname: "ボブ", turnstileToken: "cf-live-token-xyz" },
			},
		]);
	});

	it("prefers an explicitly injected turnstileBoundary over env siteId", async () => {
		const customBoundary = createTurnstileBoundary({
			siteId: "0x4AAAAAAA-injected-boundary",
			adapter: {
				async getToken() {
					return "custom-boundary-token";
				},
			},
		});
		const turnstile = resolveAppTurnstileBoundary({
			siteId: undefined,
			turnstileBoundary: customBoundary,
		});

		const sent: ClientEvent[] = [];
		await dispatchMatchJoinWithTurnstile(
			"キャロル",
			{
				turnstile,
				isConnected: () => true,
				beginRoomTransition: () => {},
				sendEvent: (event) => sent.push(event),
				onVerificationFailed: () => {},
			},
			new AbortController().signal,
			() => true,
		);

		expect(sent).toEqual([
			{
				type: "match.join",
				payload: {
					nickname: "キャロル",
					turnstileToken: "custom-boundary-token",
				},
			},
		]);
	});

	it("fails closed without sending match.join when siteId is set without adapter or token resolution fails", async () => {
		const cases = [
			resolveAppTurnstileBoundary({ siteId: "0x4AAAAAAA-no-adapter" }),
			resolveAppTurnstileBoundary({
				siteId: "0x4AAAAAAA-failing-adapter",
				turnstileAdapter: {
					async getToken() {
						return null;
					},
				},
			}),
			resolveAppTurnstileBoundary({
				siteId: "0x4AAAAAAA-throwing-adapter",
				turnstileAdapter: {
					async getToken() {
						throw new Error("widget failed");
					},
				},
			}),
		];

		for (const turnstile of cases) {
			const sent: ClientEvent[] = [];
			const errors: string[] = [];
			let transitions = 0;

			await dispatchMatchJoinWithTurnstile(
				"デイブ",
				{
					turnstile,
					isConnected: () => true,
					beginRoomTransition: () => {
						transitions += 1;
					},
					sendEvent: (event) => sent.push(event),
					onVerificationFailed: (msg) => errors.push(msg),
				},
				new AbortController().signal,
				() => true,
			);

			expect(sent).toHaveLength(0);
			expect(transitions).toBe(0);
			expect(errors).toHaveLength(1);
			expect(errors[0]).toContain("ボット対策の確認が完了できませんでした");
		}
	});
});
