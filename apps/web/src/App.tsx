import { useCallback, useEffect, useReducer, useRef } from "react";
import { ChatScreen } from "./components/ChatScreen";
import { TopScreen } from "./components/TopScreen";
import { WaitingScreen } from "./components/WaitingScreen";
import { appReducer, initialAppState } from "./domain/appState";
import { isRelayIceCandidate } from "./domain/callState";
import {
	type ClientEvent,
	type IceServerConfig,
	parseServerEvent,
	type RelayIceCandidateData,
	type ServerEvent,
	serializeClientEvent,
} from "./domain/protocol";
import {
	describeMediaError,
	requestMicrophoneAudio,
	setStreamMuted,
	stopMediaStream,
} from "./lib/audioSession";
import { type CallClient, createCallClient } from "./lib/callClient";
import { createWsClient, type WsClient } from "./lib/wsClient";
import { buildWsUrl, loadGuestUserId, saveGuestUserId } from "./lib/wsUrl";

const RECONNECT_DELAY_MS = 1500;

export function App() {
	const [state, dispatch] = useReducer(appReducer, initialAppState);

	const wsRef = useRef<WsClient | null>(null);
	const callClientRef = useRef<CallClient | null>(null);
	const localStreamRef = useRef<MediaStream | null>(null);
	const remoteAudioRef = useRef<HTMLAudioElement | null>(null);
	const remoteDescReadyRef = useRef(false);
	const pendingIceRef = useRef<RelayIceCandidateData[]>([]);
	const pendingOfferRef = useRef<{ roomId: string; sdp: string } | null>(null);
	const activeRoomIdRef = useRef<string | null>(null);
	const callMutedRef = useRef(false);
	const callEpochRef = useRef(0);

	activeRoomIdRef.current = state.roomId;
	callMutedRef.current = state.callMuted;

	const sendEvent = useCallback((event: ClientEvent) => {
		const ws = wsRef.current;
		if (ws?.readyState() !== 1) {
			return;
		}
		ws.send(serializeClientEvent(event));
	}, []);

	const cleanupCallResources = useCallback(() => {
		callEpochRef.current += 1;
		callClientRef.current?.close();
		callClientRef.current = null;
		stopMediaStream(localStreamRef.current);
		localStreamRef.current = null;
		remoteDescReadyRef.current = false;
		pendingIceRef.current = [];
		pendingOfferRef.current = null;
		if (remoteAudioRef.current) {
			remoteAudioRef.current.srcObject = null;
		}
	}, []);

	const flushPendingIce = useCallback(
		async (client: CallClient, epoch: number) => {
			const queued = pendingIceRef.current;
			pendingIceRef.current = [];
			for (const candidate of queued) {
				if (callEpochRef.current !== epoch) {
					return;
				}
				try {
					await client.addRemoteIceCandidate(candidate);
				} catch {}
			}
		},
		[],
	);

	const applyRemoteOffer = useCallback(
		async (client: CallClient, roomId: string, sdp: string, epoch: number) => {
			try {
				await client.setRemoteDescription({ type: "offer", sdp });
				if (callEpochRef.current !== epoch) {
					return;
				}
				remoteDescReadyRef.current = true;
				await flushPendingIce(client, epoch);
				const answerSdp = await client.createAnswer();
				if (callEpochRef.current !== epoch) {
					return;
				}
				sendEvent({
					type: "webrtc.answer",
					payload: { roomId, sdp: answerSdp },
				});
			} catch {
				if (callEpochRef.current !== epoch) {
					return;
				}
				cleanupCallResources();
				sendEvent({ type: "call.end", payload: { roomId } });
				dispatch({
					type: "ui.call_failed",
					message:
						"音声通話の応答に失敗しました。チャットはそのまま続けられます。",
				});
			}
		},
		[cleanupCallResources, flushPendingIce, sendEvent],
	);

	const startCallSession = useCallback(
		async (
			roomId: string,
			iceServers: IceServerConfig[],
			isCaller: boolean,
		) => {
			cleanupCallResources();
			const epoch = callEpochRef.current;

			try {
				const stream = await requestMicrophoneAudio();
				if (callEpochRef.current !== epoch) {
					stopMediaStream(stream);
					return;
				}
				localStreamRef.current = stream;
				setStreamMuted(stream, callMutedRef.current);

				const client = createCallClient({
					iceServers,
					onRelayIceCandidate: (candidate) => {
						if (callEpochRef.current !== epoch) {
							return;
						}
						sendEvent({
							type: "webrtc.ice",
							payload: {
								roomId,
								candidate: candidate.candidate,
								sdpMid: candidate.sdpMid,
								sdpMLineIndex: candidate.sdpMLineIndex,
							},
						});
					},
					onRemoteStream: (remoteStream) => {
						if (callEpochRef.current !== epoch) {
							return;
						}
						if (remoteAudioRef.current) {
							remoteAudioRef.current.srcObject = remoteStream;
							void remoteAudioRef.current.play().catch(() => {});
						}
					},
					onConnectionStateChange: (connState) => {
						if (callEpochRef.current !== epoch) {
							return;
						}
						if (connState === "connected") {
							dispatch({ type: "ui.call_connected" });
						} else if (connState === "failed") {
							cleanupCallResources();
							sendEvent({ type: "call.end", payload: { roomId } });
							dispatch({
								type: "ui.call_failed",
								message:
									"音声通話の接続に失敗しました。チャットはそのまま続けられます。",
							});
						}
					},
				});

				callClientRef.current = client;
				client.attachLocalStream(stream);

				if (isCaller) {
					const sdp = await client.createOffer();
					if (callEpochRef.current !== epoch) {
						return;
					}
					sendEvent({ type: "webrtc.offer", payload: { roomId, sdp } });
				} else if (pendingOfferRef.current?.roomId === roomId) {
					const queuedOffer = pendingOfferRef.current;
					pendingOfferRef.current = null;
					await applyRemoteOffer(client, roomId, queuedOffer.sdp, epoch);
				}
			} catch (err) {
				if (callEpochRef.current !== epoch) {
					return;
				}
				cleanupCallResources();
				sendEvent({ type: "call.end", payload: { roomId } });
				dispatch({
					type: "ui.call_failed",
					message: describeMediaError(err),
				});
			}
		},
		[applyRemoteOffer, cleanupCallResources, sendEvent],
	);

	const handleSignalingEvent = useCallback(
		async (event: ServerEvent) => {
			if (event.type === "call.ready") {
				if (activeRoomIdRef.current !== event.payload.roomId) {
					return;
				}
				await startCallSession(
					event.payload.roomId,
					event.payload.iceServers,
					event.payload.isCaller,
				);
				return;
			}
			if (event.type === "call.ended" || event.type === "peer.left") {
				if (activeRoomIdRef.current !== event.payload.roomId) {
					return;
				}
				cleanupCallResources();
				return;
			}
			if (event.type === "room.left" || event.type === "user.blocked") {
				cleanupCallResources();
				return;
			}
			if (event.type === "webrtc.offer") {
				if (activeRoomIdRef.current !== event.payload.roomId) {
					return;
				}
				const client = callClientRef.current;
				const epoch = callEpochRef.current;
				if (!client) {
					pendingOfferRef.current = {
						roomId: event.payload.roomId,
						sdp: event.payload.sdp,
					};
					return;
				}
				await applyRemoteOffer(
					client,
					event.payload.roomId,
					event.payload.sdp,
					epoch,
				);
				return;
			}
			if (event.type === "webrtc.answer") {
				const client = callClientRef.current;
				const epoch = callEpochRef.current;
				if (!client || activeRoomIdRef.current !== event.payload.roomId) {
					return;
				}
				try {
					await client.setRemoteDescription({
						type: "answer",
						sdp: event.payload.sdp,
					});
					if (callEpochRef.current !== epoch) {
						return;
					}
					remoteDescReadyRef.current = true;
					await flushPendingIce(client, epoch);
				} catch {
					if (callEpochRef.current !== epoch) {
						return;
					}
					cleanupCallResources();
					sendEvent({
						type: "call.end",
						payload: { roomId: event.payload.roomId },
					});
					dispatch({
						type: "ui.call_failed",
						message:
							"音声通話の接続処理に失敗しました。チャットはそのまま続けられます。",
					});
				}
				return;
			}
			if (event.type === "webrtc.ice") {
				if (activeRoomIdRef.current !== event.payload.roomId) {
					return;
				}
				const candidateData: RelayIceCandidateData = {
					candidate: event.payload.candidate,
					sdpMid: event.payload.sdpMid,
					sdpMLineIndex: event.payload.sdpMLineIndex,
				};
				if (!isRelayIceCandidate(candidateData.candidate)) {
					return;
				}
				const client = callClientRef.current;
				if (!client || !remoteDescReadyRef.current) {
					pendingIceRef.current.push(candidateData);
					return;
				}
				try {
					await client.addRemoteIceCandidate(candidateData);
				} catch {
					return;
				}
			}
		},
		[
			applyRemoteOffer,
			cleanupCallResources,
			flushPendingIce,
			sendEvent,
			startCallSession,
		],
	);

	const handleSignalingRef = useRef(handleSignalingEvent);
	handleSignalingRef.current = handleSignalingEvent;

	useEffect(() => {
		let disposed = false;
		let reconnectTimer: number | null = null;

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
					} else if (event.type === "match.found") {
						activeRoomIdRef.current = event.payload.roomId;
					} else if (
						event.type === "match.queued" ||
						event.type === "match.cancelled" ||
						event.type === "room.left" ||
						event.type === "user.blocked"
					) {
						activeRoomIdRef.current = null;
					}
					dispatch({ type: "server.event", event });
					void handleSignalingRef.current(event);
				},
				onClose: () => {
					if (disposed) {
						return;
					}
					cleanupCallResources();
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
			cleanupCallResources();
			wsRef.current?.close(1000, "unmount");
			wsRef.current = null;
		};
	}, [cleanupCallResources]);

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
		setStreamMuted(localStreamRef.current, state.callMuted);
	}, [state.callMuted]);

	const handleFindPartner = () => {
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
		cleanupCallResources();
		if (!state.roomId) {
			return;
		}
		sendEvent({
			type: "call.end",
			payload: { roomId: state.roomId },
		});
	};

	const handleNextPartner = () => {
		cleanupCallResources();
		sendEvent({
			type: "match.join",
			payload: { nickname: state.nickname },
		});
	};

	const handleLeaveRoom = () => {
		cleanupCallResources();
		sendEvent({
			type: "room.leave",
			payload: { roomId: state.roomId ?? "" },
		});
	};

	const handleBlockPeer = () => {
		if (!state.roomId) {
			return;
		}
		cleanupCallResources();
		sendEvent({
			type: "user.block",
			payload: { roomId: state.roomId },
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
