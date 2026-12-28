import {
	useCallback,
	useEffect,
	useMemo,
	useReducer,
	useRef,
	useState,
} from "react";
import { ChatScreen } from "./components/ChatScreen";
import { TopScreen } from "./components/TopScreen";
import { WaitingScreen } from "./components/WaitingScreen";
import {
	type AppState,
	appReducer,
	type ConnectionStatus,
	canRequestCall,
	canSendChatMessage,
	computeReconnectDelayMs,
	initialAppState,
	MAX_AUTO_RECONNECT_ATTEMPTS,
} from "./domain/appState";
import {
	type ClientEvent,
	parseServerEvent,
	serializeClientEvent,
} from "./domain/protocol";
import {
	createRemoteAudioSession,
	type RemoteAudioSession,
} from "./lib/audioSession";
import {
	type CallSessionController,
	createCallSessionController,
} from "./lib/callSessionController";
import {
	type CloudflareTurnstileAdapter,
	createCloudflareTurnstileAdapter,
} from "./lib/cloudflareTurnstileAdapter";
import {
	createTurnCredentialsClient,
	resolveTurnCredentialsMode,
} from "./lib/turnCredentialsClient";
import {
	buildMatchJoinPayload,
	createTurnstileBoundary,
	normalizeTurnstileSiteId,
	type TurnstileBoundary,
	type TurnstileWidgetAdapter,
} from "./lib/turnstileBoundary";
import { createWsClient, type WsClient } from "./lib/wsClient";
import { buildWsUrl, loadGuestUserId, saveGuestUserId } from "./lib/wsUrl";

const TURNSTILE_ERROR_MESSAGE =
	"ボット対策の確認が完了できませんでした。時間をおいて再度お試しください。";

export interface AppProps {
	turnstileAdapter?: TurnstileWidgetAdapter;
	turnstileBoundary?: TurnstileBoundary;
}

export interface ResolveAppTurnstileBoundaryOptions extends AppProps {
	siteId?: string;
}

export function shouldCreateBrowserTurnstileAdapter(
	options: ResolveAppTurnstileBoundaryOptions,
): boolean {
	return (
		!options.turnstileBoundary &&
		!options.turnstileAdapter &&
		normalizeTurnstileSiteId(options.siteId) !== null
	);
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
				deps.turnstile.reset();
				deps.onVerificationFailed(TURNSTILE_ERROR_MESSAGE);
				return;
			}
			if (!deps.isConnected()) {
				deps.turnstile.reset();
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

export function dispatchChatSend(
	state: AppState,
	text: string,
	sendEvent: (event: ClientEvent) => boolean,
): boolean {
	const trimmed = text.trim();
	if (trimmed === "" || !canSendChatMessage(state) || !state.roomId) {
		return false;
	}
	return sendEvent({
		type: "chat.send",
		payload: { roomId: state.roomId, text: trimmed },
	});
}

export function dispatchCallRequest(
	state: AppState,
	sendEvent: (event: ClientEvent) => boolean,
): boolean {
	if (!canRequestCall(state) || !state.roomId) {
		return false;
	}
	return sendEvent({
		type: "call.request",
		payload: { roomId: state.roomId },
	});
}

export function App({
	turnstileAdapter,
	turnstileBoundary: injectedTurnstileBoundary,
}: AppProps = {}) {
	const [state, dispatch] = useReducer(appReducer, initialAppState);
	const [turnstileInteractive, setTurnstileInteractive] = useState(false);

	const wsRef = useRef<WsClient | null>(null);
	const remoteAudioRef = useRef<HTMLAudioElement | null>(null);
	const remoteAudioSessionRef = useRef<RemoteAudioSession | null>(null);
	const controllerRef = useRef<CallSessionController | null>(null);
	const joinAbortRef = useRef<AbortController | null>(null);
	const joinEpochRef = useRef(0);
	const reconnectActionRef = useRef<(() => void) | null>(null);
	const turnstileContainerRef = useRef<HTMLDivElement | null>(null);
	const browserTurnstileAdapterRef = useRef<CloudflareTurnstileAdapter | null>(
		null,
	);

	const sendEvent = useCallback((event: ClientEvent): boolean => {
		const ws = wsRef.current;
		if (ws?.readyState() !== 1) {
			return false;
		}
		ws.send(serializeClientEvent(event));
		return true;
	}, []);

	const cancelPendingJoin = useCallback(() => {
		joinEpochRef.current += 1;
		joinAbortRef.current?.abort();
		joinAbortRef.current = null;
	}, []);

	const useBrowserTurnstile = shouldCreateBrowserTurnstileAdapter({
		siteId: import.meta.env.VITE_TURNSTILE_SITE_ID,
		turnstileAdapter,
		turnstileBoundary: injectedTurnstileBoundary,
	});

	useEffect(() => {
		if (!useBrowserTurnstile) {
			browserTurnstileAdapterRef.current = null;
			setTurnstileInteractive(false);
			return;
		}
		const adapter = createCloudflareTurnstileAdapter({
			getContainer: () => turnstileContainerRef.current,
			onInteractiveChange: setTurnstileInteractive,
		});
		browserTurnstileAdapterRef.current = adapter;
		return () => {
			if (browserTurnstileAdapterRef.current === adapter) {
				browserTurnstileAdapterRef.current = null;
			}
			adapter.dispose();
			setTurnstileInteractive(false);
		};
	}, [useBrowserTurnstile]);

	const delegatedBrowserTurnstileAdapter = useMemo<
		TurnstileWidgetAdapter | undefined
	>(
		() =>
			useBrowserTurnstile
				? {
						getToken: (siteId, signal) =>
							browserTurnstileAdapterRef.current?.getToken(siteId, signal) ??
							Promise.resolve(null),
						reset: () => {
							browserTurnstileAdapterRef.current?.reset?.();
						},
					}
				: undefined,
		[useBrowserTurnstile],
	);

	const turnstileBoundary = useMemo(
		() =>
			resolveAppTurnstileBoundary({
				siteId: import.meta.env.VITE_TURNSTILE_SITE_ID,
				turnstileAdapter: turnstileAdapter ?? delegatedBrowserTurnstileAdapter,
				turnstileBoundary: injectedTurnstileBoundary,
			}),
		[
			turnstileAdapter,
			delegatedBrowserTurnstileAdapter,
			injectedTurnstileBoundary,
		],
	);

	const prevTurnstileRef = useRef(turnstileBoundary);
	useEffect(() => {
		if (prevTurnstileRef.current !== turnstileBoundary) {
			prevTurnstileRef.current = turnstileBoundary;
			cancelPendingJoin();
		}
	}, [turnstileBoundary, cancelPendingJoin]);

	useEffect(() => {
		if (!turnstileInteractive) {
			return;
		}
		const handleKeyDown = (event: KeyboardEvent) => {
			if (event.key === "Escape") {
				cancelPendingJoin();
				setTurnstileInteractive(false);
			}
		};
		window.addEventListener("keydown", handleKeyDown);
		return () => {
			window.removeEventListener("keydown", handleKeyDown);
		};
	}, [turnstileInteractive, cancelPendingJoin]);

	if (remoteAudioSessionRef.current === null) {
		remoteAudioSessionRef.current = createRemoteAudioSession({
			getAudioElement: () => remoteAudioRef.current,
			onAutoplayBlockedChange: (blocked) =>
				dispatch({ type: "ui.autoplay_blocked", blocked }),
			onPlaybackError: (err) => {
				if (
					typeof err === "object" &&
					err !== null &&
					"name" in err &&
					(err as { name?: unknown }).name === "AbortError"
				) {
					return;
				}
				dispatch({
					type: "ui.set_notice",
					notice: {
						tone: "error",
						text: "相手の音声を再生できませんでした。もう一度お試しください。",
					},
				});
			},
		});
	}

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
				if (remoteStream) {
					void remoteAudioSessionRef.current?.attachStream(remoteStream);
				} else {
					remoteAudioSessionRef.current?.cleanup();
				}
			},
		});
	}

	useEffect(() => {
		let disposed = false;
		let reconnectTimer: number | null = null;
		let reconnectAttempts = 0;
		let currentStatus: ConnectionStatus = "connecting";
		const controller = controllerRef.current;
		const audioSession = remoteAudioSessionRef.current;

		const clearReconnectTimer = () => {
			if (reconnectTimer !== null) {
				window.clearTimeout(reconnectTimer);
				reconnectTimer = null;
			}
		};

		const connect = (isReconnect: boolean) => {
			if (disposed) {
				return;
			}
			clearReconnectTimer();
			const previous = wsRef.current;
			wsRef.current = null;
			if (previous) {
				previous.close(1000, "reconnect");
			}

			currentStatus = isReconnect ? "reconnecting" : "connecting";
			dispatch({ type: "ws.status", status: currentStatus });

			const url = buildWsUrl(
				window.location,
				loadGuestUserId(),
				import.meta.env.VITE_WS_URL,
			);
			const client = createWsClient(url, {
				onOpen: () => {
					if (disposed || wsRef.current !== client) {
						return;
					}
					reconnectAttempts = 0;
					currentStatus = "open";
					dispatch({ type: "ws.status", status: "open" });
				},
				onMessage: (raw) => {
					if (disposed || wsRef.current !== client) {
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
					if (disposed || wsRef.current !== client) {
						return;
					}
					wsRef.current = null;
					cancelPendingJoin();
					controller?.beginRoomTransition();
					audioSession?.cleanup();

					if (reconnectAttempts < MAX_AUTO_RECONNECT_ATTEMPTS) {
						const delayMs = computeReconnectDelayMs(reconnectAttempts);
						reconnectAttempts += 1;
						currentStatus = "reconnecting";
						dispatch({ type: "ws.status", status: "reconnecting" });
						reconnectTimer = window.setTimeout(() => {
							connect(true);
						}, delayMs);
					} else {
						currentStatus = "disconnected";
						dispatch({ type: "ws.status", status: "disconnected" });
					}
				},
			});
			wsRef.current = client;
		};

		const triggerManualReconnect = () => {
			if (disposed) {
				return;
			}
			reconnectAttempts = 0;
			connect(true);
		};

		const handleOnline = () => {
			if (disposed || currentStatus === "open") {
				return;
			}
			triggerManualReconnect();
		};

		reconnectActionRef.current = triggerManualReconnect;
		window.addEventListener("online", handleOnline);
		connect(false);

		return () => {
			disposed = true;
			reconnectActionRef.current = null;
			window.removeEventListener("online", handleOnline);
			clearReconnectTimer();
			cancelPendingJoin();
			controller?.beginRoomTransition();
			audioSession?.cleanup();
			const activeWs = wsRef.current;
			wsRef.current = null;
			activeWs?.close(1000, "unmount");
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

	const handleReconnect = () => {
		reconnectActionRef.current?.();
	};

	const handleResumeAudio = () => {
		void remoteAudioSessionRef.current?.resumePlayback();
	};

	const handleSendMessage = (text: string) => {
		dispatchChatSend(state, text, sendEvent);
	};

	const handleRequestCall = () => {
		dispatchCallRequest(state, sendEvent);
	};

	const handleAcceptCall = () => {
		if (!state.roomId || state.connectionStatus !== "open") {
			return;
		}
		sendEvent({
			type: "call.accept",
			payload: { roomId: state.roomId },
		});
	};

	const handleRejectCall = () => {
		if (!state.roomId || state.connectionStatus !== "open") {
			return;
		}
		sendEvent({
			type: "call.reject",
			payload: { roomId: state.roomId },
		});
	};

	const handleEndCall = () => {
		controllerRef.current?.cleanup();
		remoteAudioSessionRef.current?.cleanup();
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
		remoteAudioSessionRef.current?.cleanup();
		const sent = sendEvent({
			type: "room.leave",
			payload: { roomId },
		});
		if (!sent) {
			dispatch({ type: "ui.leave_room_local" });
		}
	};

	const handleBlockPeer = () => {
		const roomId = state.roomId;
		if (!roomId || state.connectionStatus !== "open") {
			return;
		}
		cancelPendingJoin();
		controllerRef.current?.beginRoomTransition();
		remoteAudioSessionRef.current?.cleanup();
		sendEvent({
			type: "user.block",
			payload: { roomId },
		});
	};

	const handleReportPeer = (reason: string) => {
		if (!state.roomId || state.connectionStatus !== "open") {
			return;
		}
		sendEvent({
			type: "user.report",
			payload: { roomId: state.roomId, reason },
		});
	};

	const handleCancelTurnstile = () => {
		cancelPendingJoin();
		setTurnstileInteractive(false);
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

			{useBrowserTurnstile && (
				<div
					className={
						turnstileInteractive
							? "patto-turnstile-host patto-turnstile-host-interactive"
							: "patto-turnstile-host"
					}
				>
					<section
						className="patto-turnstile-card"
						aria-label={turnstileInteractive ? "ボット対策の確認" : undefined}
					>
						{turnstileInteractive && (
							<p className="patto-turnstile-title">
								ボット対策の確認を完了してください
							</p>
						)}
						<div
							ref={turnstileContainerRef}
							className="patto-turnstile-widget"
						/>
						{turnstileInteractive && (
							<button
								type="button"
								className="patto-btn patto-btn-secondary patto-btn-sm"
								onClick={handleCancelTurnstile}
							>
								キャンセル
							</button>
						)}
					</section>
				</div>
			)}

			{state.screen === "top" && (
				<TopScreen
					nickname={state.nickname}
					connectionStatus={state.connectionStatus}
					notice={state.notice}
					onNicknameChange={(nickname) =>
						dispatch({ type: "ui.nickname", nickname })
					}
					onFindPartner={handleFindPartner}
					onReconnect={handleReconnect}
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
					autoplayBlocked={state.autoplayBlocked}
					incomingFromNickname={state.incomingFromNickname}
					notice={state.notice}
					reportSent={state.reportSent}
					onSendMessage={handleSendMessage}
					onRequestCall={handleRequestCall}
					onAcceptCall={handleAcceptCall}
					onRejectCall={handleRejectCall}
					onEndCall={handleEndCall}
					onToggleMute={() => dispatch({ type: "ui.call_toggle_mute" })}
					onResumeAudio={handleResumeAudio}
					onReconnect={handleReconnect}
					onNextPartner={handleNextPartner}
					onLeaveRoom={handleLeaveRoom}
					onBlockPeer={handleBlockPeer}
					onReportPeer={handleReportPeer}
				/>
			)}
		</>
	);
}
