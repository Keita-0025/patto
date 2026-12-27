import { transitionCallState } from "./callState";
import type { ChatMessageItem, ServerEvent } from "./protocol";

export type Screen = "top" | "waiting" | "chat";

export type CallPhase =
	"idle" | "offering" | "ringing" | "connecting" | "active";

export type ConnectionStatus = "connecting" | "open" | "closed";

export interface Notice {
	tone: "info" | "error" | "success";
	text: string;
}

export interface AppState {
	screen: Screen;
	connectionStatus: ConnectionStatus;
	wasDisconnected: boolean;
	userId: string | null;
	nickname: string;
	roomId: string | null;
	peerNickname: string;
	peerLeft: boolean;
	messages: ChatMessageItem[];
	callPhase: CallPhase;
	callMuted: boolean;
	callElapsedSeconds: number;
	incomingFromNickname: string | null;
	notice: Notice | null;
	reportSent: boolean;
}

export type AppAction =
	| { type: "ws.status"; status: ConnectionStatus }
	| { type: "ui.nickname"; nickname: string }
	| { type: "ui.clear_notice" }
	| { type: "ui.set_notice"; notice: Notice }
	| { type: "ui.call_connected" }
	| { type: "ui.call_failed"; message: string }
	| { type: "ui.call_toggle_mute" }
	| { type: "ui.call_tick" }
	| { type: "server.event"; event: ServerEvent };

export const initialAppState: AppState = {
	screen: "top",
	connectionStatus: "connecting",
	wasDisconnected: false,
	userId: null,
	nickname: "",
	roomId: null,
	peerNickname: "",
	peerLeft: false,
	messages: [],
	callPhase: "idle",
	callMuted: false,
	callElapsedSeconds: 0,
	incomingFromNickname: null,
	notice: null,
	reportSent: false,
};

function resetCallFields(state: AppState): AppState {
	return {
		...state,
		callPhase: "idle",
		callMuted: false,
		callElapsedSeconds: 0,
		incomingFromNickname: null,
	};
}

function resetRoomFields(state: AppState): AppState {
	return {
		...resetCallFields(state),
		roomId: null,
		peerNickname: "",
		peerLeft: false,
		messages: [],
		reportSent: false,
	};
}

function handleServerEvent(state: AppState, event: ServerEvent): AppState {
	switch (event.type) {
		case "session.ready":
			return {
				...state,
				userId: event.payload.userId,
				connectionStatus: "open",
				wasDisconnected: false,
				notice: state.wasDisconnected ? null : state.notice,
			};
		case "match.queued":
			return {
				...resetRoomFields(state),
				screen: "waiting",
				notice: null,
			};
		case "match.cancelled":
			return {
				...resetRoomFields(state),
				screen: "top",
				notice: null,
			};
		case "match.found":
			return {
				...resetRoomFields(state),
				screen: "chat",
				roomId: event.payload.roomId,
				peerNickname: event.payload.peerNickname,
				notice: null,
			};
		case "chat.message": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			if (state.messages.some((m) => m.messageId === event.payload.messageId)) {
				return state;
			}
			return {
				...state,
				messages: [
					...state.messages,
					{
						messageId: event.payload.messageId,
						senderNickname: event.payload.senderNickname,
						text: event.payload.text,
						sentAt: event.payload.sentAt,
						fromSelf: event.payload.fromSelf,
					},
				],
			};
		}
		case "call.ringing": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			const next = transitionCallState(state.callPhase, "start_offer");
			if (!next.ok || next.state !== "offering") {
				return state;
			}
			return {
				...state,
				callPhase: "offering",
				callMuted: false,
				callElapsedSeconds: 0,
				notice: null,
			};
		}
		case "call.incoming": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			const next = transitionCallState(state.callPhase, "receive_offer");
			if (!next.ok || next.state !== "ringing") {
				return state;
			}
			return {
				...state,
				callPhase: "ringing",
				incomingFromNickname: event.payload.fromNickname,
				notice: null,
			};
		}
		case "call.ready": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			const next = transitionCallState(state.callPhase, "accept");
			if (!next.ok || next.state !== "connecting") {
				return state;
			}
			return {
				...state,
				callPhase: "connecting",
				callMuted: false,
				callElapsedSeconds: 0,
				incomingFromNickname: null,
				notice: null,
			};
		}
		case "call.ended": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			if (state.callPhase === "idle" && state.notice?.tone === "error") {
				return state;
			}
			const message =
				event.payload.reason === "rejected"
					? "通話リクエストはキャンセルされました"
					: event.payload.reason === "failed"
						? "通話の接続に失敗しました。チャットは続けられます"
						: "通話を終了しました";
			return {
				...resetCallFields(state),
				notice: { tone: "info", text: message },
			};
		}
		case "room.left":
			return {
				...resetRoomFields(state),
				screen: "top",
				notice: null,
			};
		case "peer.left": {
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			return {
				...resetCallFields(state),
				peerLeft: true,
				notice: {
					tone: "info",
					text: "相手が退出しました。「次へ」で新しい相手を探せます。",
				},
			};
		}
		case "user.blocked":
			return {
				...resetRoomFields(state),
				screen: "top",
				notice: {
					tone: "success",
					text: "相手をブロックしました。今後マッチすることはありません。",
				},
			};
		case "user.reported":
			if (state.roomId !== event.payload.roomId) {
				return state;
			}
			return {
				...state,
				reportSent: true,
				notice: {
					tone: "success",
					text: "通報を受け付けました。ご協力ありがとうございます。",
				},
			};
		case "error":
			return {
				...state,
				notice: { tone: "error", text: event.payload.message },
			};
		case "webrtc.offer":
		case "webrtc.answer":
		case "webrtc.ice":
			return state;
	}
}

export function appReducer(state: AppState, action: AppAction): AppState {
	switch (action.type) {
		case "ws.status": {
			if (action.status === "closed") {
				if (state.screen === "waiting") {
					return {
						...resetRoomFields(state),
						screen: "top",
						connectionStatus: "closed",
						wasDisconnected: true,
						notice: {
							tone: "error",
							text: "サーバーとの接続が切れました。再接続しています…",
						},
					};
				}
				if (state.screen === "chat") {
					return {
						...resetCallFields(state),
						peerLeft: true,
						connectionStatus: "closed",
						wasDisconnected: true,
						notice: {
							tone: "error",
							text: "サーバーとの接続が切れました。再接続後に「次へ」で新しい相手を探せます。",
						},
					};
				}
				return {
					...resetCallFields(state),
					connectionStatus: "closed",
					wasDisconnected: true,
					notice: {
						tone: "error",
						text: "サーバーとの接続が切れました。再接続しています…",
					},
				};
			}
			if (action.status === "open") {
				return {
					...state,
					connectionStatus: "open",
					wasDisconnected: false,
					notice: state.wasDisconnected ? null : state.notice,
				};
			}
			return {
				...state,
				connectionStatus: action.status,
			};
		}
		case "ui.nickname":
			return { ...state, nickname: action.nickname };
		case "ui.clear_notice":
			return { ...state, notice: null };
		case "ui.set_notice":
			return { ...state, notice: action.notice };
		case "ui.call_connected": {
			if (state.callPhase === "active") {
				return state;
			}
			const next = transitionCallState(state.callPhase, "connect");
			if (!next.ok || next.state !== "active") {
				return state;
			}
			return {
				...state,
				callPhase: "active",
				notice: null,
			};
		}
		case "ui.call_failed":
			return {
				...resetCallFields(state),
				notice: { tone: "error", text: action.message },
			};
		case "ui.call_toggle_mute":
			if (state.callPhase !== "connecting" && state.callPhase !== "active") {
				return state;
			}
			return { ...state, callMuted: !state.callMuted };
		case "ui.call_tick":
			if (state.callPhase !== "active") {
				return state;
			}
			return {
				...state,
				callElapsedSeconds: state.callElapsedSeconds + 1,
			};
		case "server.event":
			return handleServerEvent(state, action.event);
	}
}

export function formatCallDuration(seconds: number): string {
	const clamped = Math.max(0, Math.floor(seconds));
	const mins = Math.floor(clamped / 60);
	const secs = clamped % 60;
	return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}
