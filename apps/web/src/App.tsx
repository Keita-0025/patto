import { useCallback, useEffect, useMemo, useReducer, useRef } from "react";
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
import {
	createTurnCredentialsClient,
	resolveTurnCredentialsMode,
} from "./lib/turnCredentialsClient";
import {
	buildMatchJoinPayload,
	createTurnstileBoundary,
	type TurnstileBoundary,
	type TurnstileWidgetAdapter,
} from "./lib/turnstileBoundary";
import { createWsClient, type WsClient } from "./lib/wsClient";
import { buildWsUrl, loadGuestUserId, saveGuestUserId } from "./lib/wsUrl";

const RECONNECT_DELAY_MS = 1500;
const TURNSTILE_ERROR_MESSAGE =
	"ボット対策の確認が完了できませんでした。時間をおいて再度お試しください。";

export interface AppProps {
	turnstileAdapter?: TurnstileWidgetAdapter;
	turnstileBoundary?: TurnstileBoundary;
}

export interface ResolveAppTurnstileBoundaryOptions extends AppProps {
	siteId?: string;
}

export function resolveAppTurnstileBoundary(
	options: ResolveAppTurnstileBoundaryOptions,
): TurnstileBoundary {
	if (options.turnstileBoundary) {
		return options.turnstileBoundary;
	}
	return createTurnstileBoundary({
		siteId: options.siteId,
		adapter: options.turnstileAdapter,
	});
}

export interface MatchJoinDispatchDeps {
	turnstile: TurnstileBoundary;
	isConnected: () => boolean;
	beginRoomTransition: () => void;
	sendEvent: (event: ClientEvent) => void;
	onVerificationFailed: (message: string) => void;
}

export function dispatchMatchJoinWithTurnstile(
	nickname: string,
	deps: MatchJoinDispatchDeps,
	signal: AbortSignal,
	isCurrent: () => boolean,
): Promise<void> | null {
	if (!deps.isConnected()) {
		return null;
	}
	if (!deps.turnstile.enabled) {
		deps.beginRoomTransition();
		deps.sendEvent({
			type: "match.join",
			payload: buildMatchJoinPayload(nickname),
		});
		return null;
	}
	return deps.turnstile
		.resolveToken(signal)
		.then((result) => {
			if (!isCurrent() || signal.aborted) {
				return;
			}
			if (result.status === "unavailable") {
				if (result.reason === "aborted") {
					return;
				}
				deps.onVerificationFailed(TURNSTILE_ERROR_MESSAGE);
				return;
			}
			if (!deps.isConnected()) {
				return;
			}
			deps.beginRoomTransition();
			deps.sendEvent({
				type: "match.join",
				payload: buildMatchJoinPayload(nickname, result),
			});
			deps.turnstile.reset();
		})
		.catch(() => {});
}

export function App({
	turnstileAdapter,
	turnstileBoundary: injectedTurnstileBoundary,
}: AppProps = {}) {
	const [state, dispatch] = useReducer(appReducer, initialAppState);

	const wsRef = useRef<WsClient | null>(null);
	const remoteAudioRef = useRef<HTMLAudioElement | null>(null);
	const controllerRef = useRef<CallSessionController | null>(null);
	const joinAbortRef = useRef<AbortController | null>(null);
	const joinEpochRef = useRef(0);

	const sendEvent = useCallback((event: ClientEvent) => {
		const ws = wsRef.current;
		if (ws?.readyState() !== 1) {
			return;
		}
		ws.send(serializeClientEvent(event));
	}, []);

	const cancelPendingJoin = useCallback(() => {
		joinEpochRef.current += 1;
		joinAbortRef.current?.abort();
		joinAbortRef.current = null;
	}, []);

	const turnstileBoundary = useMemo(
		() =>
			resolveAppTurnstileBoundary({
				siteId: import.meta.env.VITE_TURNSTILE_SITE_ID,
				turnstileAdapter,
				turnstileBoundary: injectedTurnstileBoundary,
			}),
		[turnstileAdapter, injectedTurnstileBoundary],
	);

	const prevTurnstileRef = useRef(turnstileBoundary);
	useEffect(() => {
		if (prevTurnstileRef.current !== turnstileBoundary) {
			prevTurnstileRef.current = turnstileBoundary;
			cancelPendingJoin();
		}
	}, [turnstileBoundary, cancelPendingJoin]);

	if (controllerRef.current === null) {
		const turnCredentialsClient = createTurnCredentialsClient({
			apiBaseUrl: import.meta.env.VITE_API_BASE_URL,
		});
		controllerRef.current = createCallSessionController({
			sendEvent,
			turnCredentialsMode: resolveTurnCredentialsMode(
				import.meta.env.VITE_TURN_CREDENTIALS_MODE,
			),
			fetchTurnCredentials: (req) =>
				turnCredentialsClient.fetchCredentials(req),
			getUserId: loadGuestUserId,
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
					if (
						event.type === "match.found" ||
						event.type === "match.queued" ||
						event.type === "room.left" ||
						event.type === "user.blocked"
					) {
						cancelPendingJoin();
					}
					dispatch({ type: "server.event", event });
					void controller?.handleServerEvent(event);
				},
				onClose: () => {
					if (disposed) {
						return;
					}
					cancelPendingJoin();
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
			cancelPendingJoin();
			controller?.beginRoomTransition();
			wsRef.current?.close(1000, "unmount");
			wsRef.current = null;
		};
	}, [cancelPendingJoin]);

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

	const requestMatchJoin = () => {
		cancelPendingJoin();
		const epoch = joinEpochRef.current;
		const abortController = new AbortController();
		const pending = dispatchMatchJoinWithTurnstile(
			state.nickname,
			{
				turnstile: turnstileBoundary,
				isConnected: () => wsRef.current?.readyState() === 1,
				beginRoomTransition: () => controllerRef.current?.beginRoomTransition(),
				sendEvent,
				onVerificationFailed: (text) =>
					dispatch({
						type: "ui.set_notice",
						notice: { tone: "error", text },
					}),
			},
			abortController.signal,
			() => joinEpochRef.current === epoch,
		);
		if (pending !== null) {
			joinAbortRef.current = abortController;
			void pending.finally(() => {
				if (joinAbortRef.current === abortController) {
					joinAbortRef.current = null;
				}
			});
		}
	};

	const handleFindPartner = () => {
		requestMatchJoin();
	};

	const handleCancelMatch = () => {
		cancelPendingJoin();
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
		requestMatchJoin();
	};

	const handleLeaveRoom = () => {
		const roomId = state.roomId ?? "";
		cancelPendingJoin();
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
		cancelPendingJoin();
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
