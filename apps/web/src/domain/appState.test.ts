import { describe, expect, it } from "vitest";
import {
	appReducer,
	canRequestCall,
	canSendChatMessage,
	computeReconnectDelayMs,
	formatCallDuration,
	initialAppState,
} from "./appState";

describe("appReducer", () => {
	it("transitions through top -> waiting -> chat -> voice call -> top", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: { type: "session.ready", payload: { userId: "u-1" } },
		});
		expect(state.connectionStatus).toBe("open");
		expect(state.userId).toBe("u-1");

		state = appReducer(state, { type: "ui.nickname", nickname: "パット" });
		state = appReducer(state, {
			type: "server.event",
			event: { type: "match.queued", payload: { nickname: "パット" } },
		});
		expect(state.screen).toBe("waiting");

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "room-1", peerNickname: "相手", isCaller: true },
			},
		});
		expect(state.screen).toBe("chat");
		expect(state.roomId).toBe("room-1");
		expect(state.peerNickname).toBe("相手");

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "chat.message",
				payload: {
					roomId: "room-1",
					messageId: "m-1",
					senderNickname: "相手",
					text: "<script>alert(1)</script>",
					sentAt: "2026-01-01T00:00:00Z",
					fromSelf: false,
				},
			},
		});
		expect(state.messages).toHaveLength(1);
		expect(state.messages[0]?.text).toBe("<script>alert(1)</script>");

		state = appReducer(state, {
			type: "server.event",
			event: { type: "call.ringing", payload: { roomId: "room-1" } },
		});
		expect(state.callPhase).toBe("offering");

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.ready",
				payload: {
					roomId: "room-1",
					iceServers: [{ urls: "turn:127.0.0.1:3478" }],
					ttlSeconds: 300,
					isCaller: true,
				},
			},
		});
		expect(state.callPhase).toBe("connecting");

		state = appReducer(state, { type: "ui.call_connected" });
		expect(state.callPhase).toBe("active");

		state = appReducer(state, { type: "ui.call_tick" });
		state = appReducer(state, { type: "ui.call_toggle_mute" });
		expect(state.callElapsedSeconds).toBe(1);
		expect(state.callMuted).toBe(true);

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.ended",
				payload: { roomId: "room-1", reason: "ended" },
			},
		});
		expect(state.callPhase).toBe("idle");
		expect(state.callMuted).toBe(false);
		expect(state.callElapsedSeconds).toBe(0);
		expect(state.screen).toBe("chat");

		state = appReducer(state, {
			type: "server.event",
			event: { type: "room.left", payload: { roomId: "room-1" } },
		});
		expect(state.screen).toBe("top");
		expect(state.roomId).toBeNull();
	});

	it("returns safely to chat on microphone failure and ignores stale room events", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "room-2", peerNickname: "ボブ", isCaller: false },
			},
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.incoming",
				payload: { roomId: "room-2", fromNickname: "ボブ" },
			},
		});
		expect(state.callPhase).toBe("ringing");

		state = appReducer(state, {
			type: "ui.call_failed",
			message: "マイクの利用が許可されませんでした。",
		});
		expect(state.screen).toBe("chat");
		expect(state.callPhase).toBe("idle");
		expect(state.notice?.tone).toBe("error");

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "peer.left",
				payload: { roomId: "old-room", reason: "left" },
			},
		});
		expect(state.peerLeft).toBe(false);
	});

	it("formats call duration in MM:SS", () => {
		expect(formatCallDuration(0)).toBe("00:00");
		expect(formatCallDuration(65)).toBe("01:05");
		expect(formatCallDuration(-3)).toBe("00:00");
	});

	it("resets waiting/chat on WS close, clears disconnect banner after reconnect, and preserves call failure error on call.ended", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: { type: "match.queued", payload: { nickname: "アリス" } },
		});
		expect(state.screen).toBe("waiting");

		state = appReducer(state, { type: "ws.status", status: "closed" });
		expect(state.screen).toBe("top");
		expect(state.notice?.tone).toBe("error");

		state = appReducer(state, { type: "ws.status", status: "connecting" });
		state = appReducer(state, { type: "ws.status", status: "open" });
		expect(state.notice).toBeNull();

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "r-10", peerNickname: "ボブ", isCaller: true },
			},
		});
		state = appReducer(state, {
			type: "server.event",
			event: { type: "call.ringing", payload: { roomId: "r-10" } },
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.ready",
				payload: {
					roomId: "r-10",
					iceServers: [{ urls: "turn:127.0.0.1:3478" }],
					ttlSeconds: 300,
					isCaller: true,
				},
			},
		});
		state = appReducer(state, { type: "ui.call_connected" });
		state = appReducer(state, { type: "ui.call_tick" });

		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.ready",
				payload: {
					roomId: "r-10",
					iceServers: [{ urls: "turn:127.0.0.1:3478" }],
					ttlSeconds: 300,
					isCaller: true,
				},
			},
		});
		expect(state.callPhase).toBe("active");
		expect(state.callElapsedSeconds).toBe(1);

		state = appReducer(state, {
			type: "ui.call_failed",
			message: "マイクの利用が許可されませんでした。",
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "call.ended",
				payload: { roomId: "r-10", reason: "ended" },
			},
		});
		expect(state.notice).toEqual({
			tone: "error",
			text: "マイクの利用が許可されませんでした。",
		});

		state = appReducer(state, { type: "ws.status", status: "closed" });
		expect(state.peerLeft).toBe(true);
	});

	it("preserves chat history across WS reconnecting -> disconnected -> open and guards offline sending", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: { type: "session.ready", payload: { userId: "u-9" } },
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "r-9", peerNickname: "ハナ", isCaller: true },
			},
		});
		state = appReducer(state, {
			type: "server.event",
			event: {
				type: "chat.message",
				payload: {
					roomId: "r-9",
					messageId: "msg-1",
					senderNickname: "ハナ",
					text: "こんにちは！",
					sentAt: "2026-01-01T00:00:00Z",
					fromSelf: false,
				},
			},
		});
		expect(canSendChatMessage(state)).toBe(true);
		expect(canRequestCall(state)).toBe(true);

		state = appReducer(state, { type: "ws.status", status: "reconnecting" });
		expect(state.screen).toBe("chat");
		expect(state.connectionStatus).toBe("reconnecting");
		expect(state.wasDisconnected).toBe(true);
		expect(state.peerNickname).toBe("ハナ");
		expect(state.messages).toHaveLength(1);
		expect(state.messages[0]?.text).toBe("こんにちは！");
		expect(canSendChatMessage(state)).toBe(false);
		expect(canRequestCall(state)).toBe(false);

		state = appReducer(state, { type: "ws.status", status: "disconnected" });
		expect(state.screen).toBe("chat");
		expect(state.connectionStatus).toBe("disconnected");
		expect(state.messages).toHaveLength(1);
		expect(canSendChatMessage(state)).toBe(false);
		expect(canRequestCall(state)).toBe(false);

		state = appReducer(state, { type: "ws.status", status: "open" });
		expect(state.connectionStatus).toBe("open");
		expect(state.wasDisconnected).toBe(false);
		expect(state.messages).toHaveLength(1);
		expect(state.notice).toEqual({
			tone: "info",
			text: "サーバーに再接続しました。「次へ」で新しい相手を探せます。",
		});

		state = appReducer(state, { type: "ui.leave_room_local" });
		expect(state.screen).toBe("top");
		expect(state.roomId).toBeNull();
		expect(state.messages).toHaveLength(0);
		expect(state.notice).toBeNull();
	});

	it("returns waiting screen to top on WS reconnecting without duplicating notices", () => {
		let state = appReducer(initialAppState, {
			type: "server.event",
			event: { type: "match.queued", payload: { nickname: "アリス" } },
		});
		expect(state.screen).toBe("waiting");

		state = appReducer(state, { type: "ws.status", status: "reconnecting" });
		expect(state.screen).toBe("top");
		expect(state.connectionStatus).toBe("reconnecting");
		expect(state.notice).toBeNull();
	});

	it("clears autoplayBlocked on call end, call failure, peer leave, room leave, block, WS disconnect, and room transition", () => {
		const enterActiveCallWithBlockedAudio = (roomId: string) => {
			let s = appReducer(initialAppState, {
				type: "server.event",
				event: { type: "session.ready", payload: { userId: "u-20" } },
			});
			s = appReducer(s, {
				type: "server.event",
				event: {
					type: "match.found",
					payload: { roomId, peerNickname: "ケン", isCaller: false },
				},
			});
			s = appReducer(s, { type: "ui.autoplay_blocked", blocked: true });
			expect(s.autoplayBlocked).toBe(false);

			s = appReducer(s, {
				type: "server.event",
				event: {
					type: "call.incoming",
					payload: { roomId, fromNickname: "ケン" },
				},
			});
			s = appReducer(s, {
				type: "server.event",
				event: {
					type: "call.ready",
					payload: {
						roomId,
						iceServers: [{ urls: "turn:127.0.0.1:3478" }],
						ttlSeconds: 300,
						isCaller: false,
					},
				},
			});
			s = appReducer(s, { type: "ui.autoplay_blocked", blocked: true });
			expect(s.autoplayBlocked).toBe(true);
			s = appReducer(s, { type: "ui.call_connected" });
			expect(s.autoplayBlocked).toBe(true);
			return s;
		};

		const afterCallEnded = appReducer(enterActiveCallWithBlockedAudio("r-20"), {
			type: "server.event",
			event: {
				type: "call.ended",
				payload: { roomId: "r-20", reason: "ended" },
			},
		});
		expect(afterCallEnded.autoplayBlocked).toBe(false);

		const afterCallFailed = appReducer(
			enterActiveCallWithBlockedAudio("r-21"),
			{
				type: "ui.call_failed",
				message: "接続に失敗しました",
			},
		);
		expect(afterCallFailed.autoplayBlocked).toBe(false);

		const afterPeerLeft = appReducer(enterActiveCallWithBlockedAudio("r-22"), {
			type: "server.event",
			event: {
				type: "peer.left",
				payload: { roomId: "r-22", reason: "left" },
			},
		});
		expect(afterPeerLeft.autoplayBlocked).toBe(false);

		const afterRoomLeft = appReducer(enterActiveCallWithBlockedAudio("r-23"), {
			type: "server.event",
			event: { type: "room.left", payload: { roomId: "r-23" } },
		});
		expect(afterRoomLeft.autoplayBlocked).toBe(false);

		const afterBlocked = appReducer(enterActiveCallWithBlockedAudio("r-24"), {
			type: "server.event",
			event: { type: "user.blocked", payload: { roomId: "r-24" } },
		});
		expect(afterBlocked.autoplayBlocked).toBe(false);

		const afterNextMatch = appReducer(enterActiveCallWithBlockedAudio("r-25"), {
			type: "server.event",
			event: {
				type: "match.found",
				payload: { roomId: "r-26", peerNickname: "サクラ", isCaller: true },
			},
		});
		expect(afterNextMatch.roomId).toBe("r-26");
		expect(afterNextMatch.autoplayBlocked).toBe(false);

		const afterReconnecting = appReducer(
			enterActiveCallWithBlockedAudio("r-27"),
			{ type: "ws.status", status: "reconnecting" },
		);
		expect(afterReconnecting.autoplayBlocked).toBe(false);

		const afterDisconnected = appReducer(
			enterActiveCallWithBlockedAudio("r-28"),
			{ type: "ws.status", status: "disconnected" },
		);
		expect(afterDisconnected.autoplayBlocked).toBe(false);
	});

	it("computes bounded reconnect backoff delays", () => {
		expect(computeReconnectDelayMs(0)).toBe(1500);
		expect(computeReconnectDelayMs(1)).toBe(3000);
		expect(computeReconnectDelayMs(2)).toBe(6000);
		expect(computeReconnectDelayMs(3)).toBe(10000);
		expect(computeReconnectDelayMs(4)).toBe(15000);
		expect(computeReconnectDelayMs(10)).toBe(15000);
		expect(computeReconnectDelayMs(-1)).toBe(1500);
	});
});
