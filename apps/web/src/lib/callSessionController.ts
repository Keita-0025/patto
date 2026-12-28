import { isRelayIceCandidate } from "../domain/callState";
import type {
	ClientEvent,
	IceServerConfig,
	RelayIceCandidateData,
	ServerEvent,
} from "../domain/protocol";
import {
	describeMediaError,
	requestMicrophoneAudio,
	setStreamMuted,
	stopMediaStream,
} from "./audioSession";
import {
	type CallClient,
	type CallClientOptions,
	createCallClient,
} from "./callClient";
import {
	createTurnCredentialsClient,
	describeTurnCredentialsError,
	type TurnCredentials,
	type TurnCredentialsMode,
	type TurnCredentialsRequest,
} from "./turnCredentialsClient";

export interface CallSessionControllerDeps {
	sendEvent: (event: ClientEvent) => void;
	onCallConnected: () => void;
	onCallFailed: (message: string) => void;
	onRemoteStream: (stream: MediaStream | null) => void;
	requestMicrophone?: () => Promise<MediaStream>;
	createClient?: (options: CallClientOptions) => CallClient;
	applyMute?: (stream: MediaStream | null, muted: boolean) => void;
	stopStream?: (stream: MediaStream | null) => void;
	turnCredentialsMode?: TurnCredentialsMode;
	fetchTurnCredentials?: (
		request: TurnCredentialsRequest,
	) => Promise<TurnCredentials>;
	getUserId?: () => string | null;
}

export interface CallSessionController {
	beginRoomTransition(): void;
	cleanup(): void;
	setMuted(muted: boolean): void;
	handleServerEvent(event: ServerEvent): Promise<void>;
	activeRoomId(): string | null;
}

export function createCallSessionController(
	deps: CallSessionControllerDeps,
): CallSessionController {
	const requestMic = deps.requestMicrophone ?? requestMicrophoneAudio;
	const makeClient = deps.createClient ?? createCallClient;
	const applyMute = deps.applyMute ?? setStreamMuted;
	const stopStream = deps.stopStream ?? stopMediaStream;
	const turnCredentialsMode: TurnCredentialsMode =
		deps.turnCredentialsMode ?? "auto";
	const fetchCredentials =
		deps.fetchTurnCredentials ?? createTurnCredentialsClient().fetchCredentials;

	let activeRoomId: string | null = null;
	let currentUserId: string | null = null;
	let sessionActive = false;
	let callEpoch = 0;
	let callMuted = false;
	let callClient: CallClient | null = null;
	let localStream: MediaStream | null = null;
	let credentialsAbortController: AbortController | null = null;
	let remoteDescReady = false;
	let pendingIce: RelayIceCandidateData[] = [];
	let pendingOffer: { roomId: string; sdp: string } | null = null;

	const isCurrent = (epoch: number, roomId: string): boolean =>
		callEpoch === epoch && activeRoomId === roomId;

	const cleanup = () => {
		callEpoch += 1;
		sessionActive = false;
		credentialsAbortController?.abort();
		credentialsAbortController = null;
		callClient?.close();
		callClient = null;
		stopStream(localStream);
		localStream = null;
		remoteDescReady = false;
		pendingIce = [];
		pendingOffer = null;
		deps.onRemoteStream(null);
	};

	const beginRoomTransition = () => {
		activeRoomId = null;
		cleanup();
	};

	const flushPendingIce = async (
		client: CallClient,
		epoch: number,
		roomId: string,
	) => {
		const queued = pendingIce;
		pendingIce = [];
		for (const candidate of queued) {
			if (!isCurrent(epoch, roomId)) {
				return;
			}
			try {
				await client.addRemoteIceCandidate(candidate);
			} catch {}
		}
	};

	const applyRemoteOffer = async (
		client: CallClient,
		roomId: string,
		sdp: string,
		epoch: number,
	) => {
		try {
			await client.setRemoteDescription({ type: "offer", sdp });
			if (!isCurrent(epoch, roomId)) {
				return;
			}
			remoteDescReady = true;
			await flushPendingIce(client, epoch, roomId);
			const answerSdp = await client.createAnswer();
			if (!isCurrent(epoch, roomId)) {
				return;
			}
			deps.sendEvent({
				type: "webrtc.answer",
				payload: { roomId, sdp: answerSdp },
			});
		} catch {
			if (!isCurrent(epoch, roomId)) {
				return;
			}
			cleanup();
			deps.sendEvent({ type: "call.end", payload: { roomId } });
			deps.onCallFailed(
				"音声通話の応答に失敗しました。チャットはそのまま続けられます。",
			);
		}
	};

	const startCallSession = async (
		roomId: string,
		iceServers: IceServerConfig[],
		isCaller: boolean,
	) => {
		if (activeRoomId !== roomId || sessionActive) {
			return;
		}
		cleanup();
		sessionActive = true;
		const epoch = callEpoch;

		let resolvedIceServers: IceServerConfig[] = iceServers;
		const shouldFetchHttp =
			turnCredentialsMode === "http" ||
			(turnCredentialsMode === "auto" && iceServers.length === 0);

		if (shouldFetchHttp) {
			const abortController = new AbortController();
			credentialsAbortController = abortController;
			try {
				const userId = currentUserId ?? deps.getUserId?.() ?? "";
				const credentials = await fetchCredentials({
					roomId,
					userId,
					signal: abortController.signal,
				});
				if (!isCurrent(epoch, roomId)) {
					return;
				}
				resolvedIceServers = credentials.iceServers;
			} catch (err) {
				if (!isCurrent(epoch, roomId)) {
					return;
				}
				cleanup();
				deps.sendEvent({ type: "call.end", payload: { roomId } });
				deps.onCallFailed(describeTurnCredentialsError(err));
				return;
			} finally {
				if (credentialsAbortController === abortController) {
					credentialsAbortController = null;
				}
			}
		}

		try {
			const stream = await requestMic();
			if (!isCurrent(epoch, roomId)) {
				stopStream(stream);
				return;
			}
			localStream = stream;
			applyMute(stream, callMuted);

			const client = makeClient({
				iceServers: resolvedIceServers,
				onRelayIceCandidate: (candidate) => {
					if (!isCurrent(epoch, roomId)) {
						return;
					}
					deps.sendEvent({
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
					if (!isCurrent(epoch, roomId)) {
						return;
					}
					deps.onRemoteStream(remoteStream);
				},
				onConnectionStateChange: (connState) => {
					if (!isCurrent(epoch, roomId)) {
						return;
					}
					if (connState === "connected") {
						deps.onCallConnected();
					} else if (connState === "failed") {
						cleanup();
						deps.sendEvent({ type: "call.end", payload: { roomId } });
						deps.onCallFailed(
							"音声通話の接続に失敗しました。チャットはそのまま続けられます。",
						);
					}
				},
			});

			callClient = client;
			client.attachLocalStream(stream);

			if (isCaller) {
				const sdp = await client.createOffer();
				if (!isCurrent(epoch, roomId)) {
					return;
				}
				deps.sendEvent({ type: "webrtc.offer", payload: { roomId, sdp } });
			} else if (pendingOffer?.roomId === roomId) {
				const queuedOffer = pendingOffer;
				pendingOffer = null;
				await applyRemoteOffer(client, roomId, queuedOffer.sdp, epoch);
			}
		} catch (err) {
			if (!isCurrent(epoch, roomId)) {
				return;
			}
			cleanup();
			deps.sendEvent({ type: "call.end", payload: { roomId } });
			deps.onCallFailed(describeMediaError(err));
		}
	};

	const handleServerEvent = async (event: ServerEvent) => {
		if (event.type === "session.ready") {
			currentUserId = event.payload.userId;
			return;
		}
		if (event.type === "match.found") {
			cleanup();
			activeRoomId = event.payload.roomId;
			return;
		}
		if (
			event.type === "match.queued" ||
			event.type === "match.cancelled" ||
			event.type === "room.left" ||
			event.type === "user.blocked"
		) {
			beginRoomTransition();
			return;
		}
		if (event.type === "call.ended" || event.type === "peer.left") {
			if (activeRoomId !== event.payload.roomId) {
				return;
			}
			cleanup();
			return;
		}
		if (event.type === "call.ready") {
			if (activeRoomId !== event.payload.roomId) {
				return;
			}
			await startCallSession(
				event.payload.roomId,
				event.payload.iceServers,
				event.payload.isCaller,
			);
			return;
		}
		if (event.type === "webrtc.offer") {
			if (activeRoomId !== event.payload.roomId) {
				return;
			}
			const client = callClient;
			const epoch = callEpoch;
			if (!client) {
				pendingOffer = {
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
			const client = callClient;
			const epoch = callEpoch;
			if (!client || activeRoomId !== event.payload.roomId) {
				return;
			}
			try {
				await client.setRemoteDescription({
					type: "answer",
					sdp: event.payload.sdp,
				});
				if (!isCurrent(epoch, event.payload.roomId)) {
					return;
				}
				remoteDescReady = true;
				await flushPendingIce(client, epoch, event.payload.roomId);
			} catch {
				if (!isCurrent(epoch, event.payload.roomId)) {
					return;
				}
				cleanup();
				deps.sendEvent({
					type: "call.end",
					payload: { roomId: event.payload.roomId },
				});
				deps.onCallFailed(
					"音声通話の接続処理に失敗しました。チャットはそのまま続けられます。",
				);
			}
			return;
		}
		if (event.type === "webrtc.ice") {
			if (activeRoomId !== event.payload.roomId) {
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
			const client = callClient;
			if (!client || !remoteDescReady) {
				pendingIce.push(candidateData);
				return;
			}
			try {
				await client.addRemoteIceCandidate(candidateData);
			} catch {
				return;
			}
		}
	};

	return {
		beginRoomTransition,
		cleanup,
		setMuted(muted: boolean) {
			callMuted = muted;
			applyMute(localStream, muted);
		},
		handleServerEvent,
		activeRoomId: () => activeRoomId,
	};
}
