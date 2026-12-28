import { describe, expect, it } from "vitest";
import {
	dispatchCallRequest,
	dispatchChatSend,
	dispatchMatchJoinWithTurnstile,
	resolveAppTurnstileBoundary,
} from "./App";
import {
	isNearBottom,
	resolveNextScrollFollowState,
} from "./components/ChatScreen";
import { appReducer, initialAppState } from "./domain/appState";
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

describe("App offline send/call guards and smart auto-scroll detection", () => {
	it("guards chat.send and call.request when offline or peer has left", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: { type: "session.ready", payload: { userId: "u-1" } },
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "room-1", peerNickname: "ボブ", isCaller: true },
			},
		});

		const sent: ClientEvent[] = [];
		const sendEvent = (event: ClientEvent) => {
			sent.push(event);
			return true;
		};

		expect(dispatchChatSend(state, "   ", sendEvent)).toBe(false);
		expect(dispatchChatSend(state, "  やっほー  ", sendEvent)).toBe(true);
		expect(dispatchCallRequest(state, sendEvent)).toBe(true);
		expect(sent).toEqual([
			{ type: "chat.send", payload: { roomId: "room-1", text: "やっほー" } },
			{ type: "call.request", payload: { roomId: "room-1" } },
		]);

		const offeringState = appReducer(state, {
			type: "server.event",
			event: { type: "call.ringing", payload: { roomId: "room-1" } },
		});
		expect(dispatchCallRequest(offeringState, sendEvent)).toBe(false);

		const peerLeftState = appReducer(state, {
			type: "server.event",
			event: {
				type: "peer.left",
				payload: { roomId: "room-1", reason: "left" },
			},
		});
		expect(dispatchChatSend(peerLeftState, "退出後送信", sendEvent)).toBe(
			false,
		);
		expect(dispatchCallRequest(peerLeftState, sendEvent)).toBe(false);

		const reconnectingState = appReducer(state, {
			type: "ws.status",
			status: "reconnecting",
		});
		expect(
			dispatchChatSend(reconnectingState, "オフライン送信", sendEvent),
		).toBe(false);
		expect(dispatchCallRequest(reconnectingState, sendEvent)).toBe(false);

		const disconnectedState = appReducer(reconnectingState, {
			type: "ws.status",
			status: "disconnected",
		});
		expect(dispatchChatSend(disconnectedState, "切断後送信", sendEvent)).toBe(
			false,
		);
		expect(dispatchCallRequest(disconnectedState, sendEvent)).toBe(false);
		expect(sent).toHaveLength(2);
	});

	it("detects whether scroll position is near bottom and preserves follow during smooth downward scroll", () => {
		expect(
			isNearBottom({ scrollTop: 420, clientHeight: 500, scrollHeight: 1000 }),
		).toBe(true);
		expect(
			isNearBottom({ scrollTop: 500, clientHeight: 500, scrollHeight: 1000 }),
		).toBe(true);
		expect(
			isNearBottom({ scrollTop: 419, clientHeight: 500, scrollHeight: 1000 }),
		).toBe(false);
		expect(
			isNearBottom({ scrollTop: 0, clientHeight: 500, scrollHeight: 1000 }),
		).toBe(false);

		const midSmoothScroll = resolveNextScrollFollowState(
			{ stickToBottom: true, programmaticScroll: true, lastScrollTop: 100 },
			{ scrollTop: 260, clientHeight: 500, scrollHeight: 1000 },
		);
		expect(midSmoothScroll).toEqual({
			stickToBottom: true,
			programmaticScroll: true,
			lastScrollTop: 260,
		});

		const arrivedBottom = resolveNextScrollFollowState(midSmoothScroll, {
			scrollTop: 480,
			clientHeight: 500,
			scrollHeight: 1000,
		});
		expect(arrivedBottom).toEqual({
			stickToBottom: true,
			programmaticScroll: false,
			lastScrollTop: 480,
		});

		const userScrolledUp = resolveNextScrollFollowState(midSmoothScroll, {
			scrollTop: 180,
			clientHeight: 500,
			scrollHeight: 1000,
		});
		expect(userScrolledUp).toEqual({
			stickToBottom: false,
			programmaticScroll: false,
			lastScrollTop: 180,
		});
	});
});
