import { useCallback, useEffect, useReducer, useRef } from "react";
import { ChatScreen } from "./components/ChatScreen";
import { TopScreen } from "./components/TopScreen";
import { WaitingScreen } from "./components/WaitingScreen";
import { appReducer, initialAppState } from "./domain/appState";
import {
	type ClientEvent,
	parseServerEvent,
	serializeClientEvent,
} from "./domain/protocol";
import {
	type CallSessionController,
	createCallSessionController,
} from "./lib/callSessionController";
import { createWsClient, type WsClient } from "./lib/wsClient";
import { buildWsUrl, loadGuestUserId, saveGuestUserId } from "./lib/wsUrl";

const RECONNECT_DELAY_MS = 1500;

export function App() {
	const [state, dispatch] = useReducer(appReducer, initialAppState);

	const wsRef = useRef<WsClient | null>(null);
	const remoteAudioRef = useRef<HTMLAudioElement | null>(null);
	const controllerRef = useRef<CallSessionController | null>(null);

	const sendEvent = useCallback((event: ClientEvent) => {
		const ws = wsRef.current;
		if (ws?.readyState() !== 1) {
			return;
		}
		ws.send(serializeClientEvent(event));
	}, []);

	if (controllerRef.current === null) {
		controllerRef.current = createCallSessionController({
			sendEvent,
			onCallConnected: () => dispatch({ type: "ui.call_connected" }),
			onCallFailed: (message) => dispatch({ type: "ui.call_failed", message }),
			onRemoteStream: (remoteStream) => {
				if (!remoteAudioRef.current) {
					return;
				}
				remoteAudioRef.current.srcObject = remoteStream;
				if (remoteStream) {
					void remoteAudioRef.current.play().catch(() => {});
				}
			},
		});
	}

	useEffect(() => {
		let disposed = false;
		let reconnectTimer: number | null = null;
		const controller = controllerRef.current;

		const connect = () => {
			if (disposed) {
				return;
			}
			dispatch({ type: "ws.status", status: "connecting" });
			const url = buildWsUrl(
				window.location,
				loadGuestUserId(),
				import.meta.env.VITE_WS_URL,
			);
			const client = createWsClient(url, {
				onOpen: () => {
					if (!disposed) {
						dispatch({ type: "ws.status", status: "open" });
					}
				},
				onMessage: (raw) => {
					if (disposed) {
						return;
					}
					const event = parseServerEvent(raw);
					if (!event) {
						return;
					}
					if (event.type === "session.ready") {
						saveGuestUserId(event.payload.userId);
					}
					dispatch({ type: "server.event", event });
					void controller?.handleServerEvent(event);
				},
				onClose: () => {
					if (disposed) {
						return;
					}
					controller?.beginRoomTransition();
					dispatch({ type: "ws.status", status: "closed" });
					reconnectTimer = window.setTimeout(connect, RECONNECT_DELAY_MS);
				},
			});
			wsRef.current = client;
		};

		connect();

		return () => {
			disposed = true;
			if (reconnectTimer !== null) {
				window.clearTimeout(reconnectTimer);
			}
			controller?.beginRoomTransition();
			wsRef.current?.close(1000, "unmount");
			wsRef.current = null;
		};
	}, []);

	useEffect(() => {
		if (state.callPhase !== "active") {
			return;
		}
		const timer = window.setInterval(() => {
			dispatch({ type: "ui.call_tick" });
		}, 1000);
		return () => {
			window.clearInterval(timer);
		};
	}, [state.callPhase]);

	useEffect(() => {
		controllerRef.current?.setMuted(state.callMuted);
	}, [state.callMuted]);

	const handleFindPartner = () => {
		controllerRef.current?.beginRoomTransition();
		sendEvent({
			type: "match.join",
			payload: { nickname: state.nickname },
		});
	};

	const handleCancelMatch = () => {
		sendEvent({ type: "match.cancel", payload: {} });
	};

	const handleSendMessage = (text: string) => {
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "chat.send",
			payload: { roomId: state.roomId, text },
		});
	};

	const handleRequestCall = () => {
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "call.request",
			payload: { roomId: state.roomId },
		});
	};

	const handleAcceptCall = () => {
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "call.accept",
			payload: { roomId: state.roomId },
		});
	};

	const handleRejectCall = () => {
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "call.reject",
			payload: { roomId: state.roomId },
		});
	};

	const handleEndCall = () => {
		controllerRef.current?.cleanup();
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "call.end",
			payload: { roomId: state.roomId },
		});
	};

	const handleNextPartner = () => {
		controllerRef.current?.beginRoomTransition();
		sendEvent({
			type: "match.join",
			payload: { nickname: state.nickname },
		});
	};

	const handleLeaveRoom = () => {
		const roomId = state.roomId ?? "";
		controllerRef.current?.beginRoomTransition();
		sendEvent({
			type: "room.leave",
			payload: { roomId },
		});
	};

	const handleBlockPeer = () => {
		const roomId = state.roomId;
		if (!roomId) {
			return;
		}
		controllerRef.current?.beginRoomTransition();
		sendEvent({
			type: "user.block",
			payload: { roomId },
		});
	};

	const handleReportPeer = (reason: string) => {
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "user.report",
			payload: { roomId: state.roomId, reason },
		});
	};

	return (
		<>
			<audio
				ref={remoteAudioRef}
				autoPlay
				playsInline
				className="patto-audio-hidden"
			>
				<track kind="captions" />
			</audio>

			{state.screen === "top" && (
				<TopScreen
					nickname={state.nickname}
					connectionStatus={state.connectionStatus}
					notice={state.notice}
					onNicknameChange={(nickname) =>
						dispatch({ type: "ui.nickname", nickname })
					}
					onFindPartner={handleFindPartner}
				/>
			)}

			{state.screen === "waiting" && (
				<WaitingScreen
					nickname={state.nickname}
					notice={state.notice}
					onCancel={handleCancelMatch}
				/>
			)}

			{state.screen === "chat" && (
				<ChatScreen
					key={state.roomId ?? "chat"}
					connectionStatus={state.connectionStatus}
					peerNickname={state.peerNickname}
					peerLeft={state.peerLeft}
					messages={state.messages}
					callPhase={state.callPhase}
					callMuted={state.callMuted}
					callElapsedSeconds={state.callElapsedSeconds}
					incomingFromNickname={state.incomingFromNickname}
					notice={state.notice}
					reportSent={state.reportSent}
					onSendMessage={handleSendMessage}
					onRequestCall={handleRequestCall}
					onAcceptCall={handleAcceptCall}
					onRejectCall={handleRejectCall}
					onEndCall={handleEndCall}
					onToggleMute={() => dispatch({ type: "ui.call_toggle_mute" })}
					onNextPartner={handleNextPartner}
					onLeaveRoom={handleLeaveRoom}
					onBlockPeer={handleBlockPeer}
					onReportPeer={handleReportPeer}
				/>
			)}
		</>
	);
}
