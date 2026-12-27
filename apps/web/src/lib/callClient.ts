import { isRelayIceCandidate } from "../domain/callState";

export interface RelayIceCandidatePayload {
	candidate: string;
	sdpMid: string | null;
	sdpMLineIndex: number | null;
}

export interface PeerConnectionLike {
	setOnIceCandidate(
		handler: ((event: { candidate: RTCIceCandidate | null }) => void) | null,
	): void;
	setRemoteDescription(description: RTCSessionDescriptionInit): Promise<void>;
	addIceCandidate(candidate: RTCIceCandidateInit): Promise<void>;
	close(): void;
	addTrack?(track: MediaStreamTrack, ...streams: MediaStream[]): void;
	createOffer?(): Promise<RTCSessionDescriptionInit>;
	createAnswer?(): Promise<RTCSessionDescriptionInit>;
	setLocalDescription?(description: RTCSessionDescriptionInit): Promise<void>;
	setOnTrack?(handler: ((stream: MediaStream) => void) | null): void;
	setOnConnectionStateChange?(
		handler: ((state: RTCPeerConnectionState) => void) | null,
	): void;
}

export type PeerConnectionFactory = (
	config: RTCConfiguration,
) => PeerConnectionLike;

export interface CallClientOptions {
	iceServers: RTCIceServer[];
	onRelayIceCandidate: (candidate: RelayIceCandidatePayload) => void;
	onRemoteStream?: (stream: MediaStream) => void;
	onConnectionStateChange?: (state: RTCPeerConnectionState) => void;
	createPeerConnection?: PeerConnectionFactory;
}

export interface CallClient {
	attachLocalStream(stream: MediaStream): void;
	createOffer(): Promise<string>;
	createAnswer(): Promise<string>;
	setRemoteDescription(description: RTCSessionDescriptionInit): Promise<void>;
	addRemoteIceCandidate(candidate: RelayIceCandidatePayload): Promise<boolean>;
	close(): void;
}

function validateTurnUrl(raw: string): string {
	const trimmed = raw.trim();
	const lower = trimmed.toLowerCase();
	const prefix = lower.startsWith("turns:")
		? "turns:"
		: lower.startsWith("turn:")
			? "turn:"
			: null;
	if (!prefix) {
		throw new Error(`callClient: non-TURN iceServer rejected (${raw})`);
	}
	const rest = trimmed.slice(prefix.length);
	const hostPart = rest.split(/[/?]/)[0] ?? "";
	let host = "";
	if (hostPart.startsWith("[")) {
		const closeIdx = hostPart.indexOf("]");
		if (closeIdx <= 1) {
			throw new Error(`callClient: TURN iceServer invalid IPv6 host (${raw})`);
		}
		host = hostPart.slice(1, closeIdx);
	} else {
		host = hostPart.split(":")[0] ?? "";
	}
	if (host === "") {
		throw new Error(`callClient: TURN iceServer missing host (${raw})`);
	}
	return trimmed;
}

function validateSdpRelayCandidates(sdp: string | undefined): void {
	if (!sdp) {
		return;
	}
	for (const rawLine of sdp.split(/\r?\n/)) {
		const line = rawLine.trim();
		if (!line.startsWith("a=candidate:")) {
			continue;
		}
		const candidate = line.slice("a=".length);
		if (!isRelayIceCandidate(candidate)) {
			throw new Error("callClient: non-relay candidate in SDP rejected");
		}
	}
}

function cloneAndValidateTurnServers(
	iceServers: RTCIceServer[],
): RTCIceServer[] {
	if (iceServers.length === 0) {
		throw new Error("callClient: at least one TURN server is required");
	}
	return iceServers.map((server) => {
		const rawUrls = Array.isArray(server.urls) ? server.urls : [server.urls];
		if (rawUrls.length === 0) {
			throw new Error("callClient: empty iceServer urls");
		}
		const validatedUrls = rawUrls.map(validateTurnUrl);
		return {
			...server,
			urls: Array.isArray(server.urls)
				? validatedUrls
				: (validatedUrls[0] ?? ""),
		};
	});
}

function createBrowserPeerConnection(
	config: RTCConfiguration,
): PeerConnectionLike {
	const pc = new RTCPeerConnection(config);
	return {
		setOnIceCandidate(handler) {
			pc.onicecandidate = handler;
		},
		setRemoteDescription(description) {
			return pc.setRemoteDescription(description);
		},
		addIceCandidate(candidate) {
			return pc.addIceCandidate(candidate);
		},
		addTrack(track, ...streams) {
			pc.addTrack(track, ...streams);
		},
		createOffer() {
			return pc.createOffer();
		},
		createAnswer() {
			return pc.createAnswer();
		},
		setLocalDescription(description) {
			return pc.setLocalDescription(description);
		},
		setOnTrack(handler) {
			pc.ontrack = handler
				? (event) => {
						const stream =
							event.streams[0] ??
							(event.track ? new MediaStream([event.track]) : undefined);
						if (stream) {
							handler(stream);
						}
					}
				: null;
		},
		setOnConnectionStateChange(handler) {
			pc.onconnectionstatechange = handler
				? () => handler(pc.connectionState)
				: null;
		},
		close() {
			pc.close();
		},
	};
}

export function createCallClient(options: CallClientOptions): CallClient {
	const safeServers = cloneAndValidateTurnServers(options.iceServers);

	const factory: PeerConnectionFactory =
		options.createPeerConnection ?? createBrowserPeerConnection;

	const pc = factory({
		iceServers: safeServers,
		iceTransportPolicy: "relay",
	});

	let closed = false;

	pc.setOnIceCandidate((event) => {
		if (closed) {
			return;
		}
		const raw = event.candidate?.candidate ?? "";
		if (!isRelayIceCandidate(raw)) {
			return;
		}
		options.onRelayIceCandidate({
			candidate: raw,
			sdpMid: event.candidate?.sdpMid ?? null,
			sdpMLineIndex: event.candidate?.sdpMLineIndex ?? null,
		});
	});

	if (options.onRemoteStream) {
		const handleTrack = options.onRemoteStream;
		pc.setOnTrack?.((stream) => {
			if (!closed) {
				handleTrack(stream);
			}
		});
	}

	if (options.onConnectionStateChange) {
		const handleState = options.onConnectionStateChange;
		pc.setOnConnectionStateChange?.((state) => {
			if (!closed) {
				handleState(state);
			}
		});
	}

	return {
		attachLocalStream(stream) {
			if (closed) {
				throw new Error("callClient: connection is closed");
			}
			for (const track of stream.getAudioTracks()) {
				pc.addTrack?.(track, stream);
			}
		},
		async createOffer() {
			if (closed) {
				throw new Error("callClient: connection is closed");
			}
			if (!pc.createOffer || !pc.setLocalDescription) {
				throw new Error("callClient: peer connection does not support offer");
			}
			const offer = await pc.createOffer();
			if (!offer.sdp) {
				throw new Error("callClient: generated offer missing sdp");
			}
			validateSdpRelayCandidates(offer.sdp);
			await pc.setLocalDescription(offer);
			return offer.sdp;
		},
		async createAnswer() {
			if (closed) {
				throw new Error("callClient: connection is closed");
			}
			if (!pc.createAnswer || !pc.setLocalDescription) {
				throw new Error("callClient: peer connection does not support answer");
			}
			const answer = await pc.createAnswer();
			if (!answer.sdp) {
				throw new Error("callClient: generated answer missing sdp");
			}
			validateSdpRelayCandidates(answer.sdp);
			await pc.setLocalDescription(answer);
			return answer.sdp;
		},
		async setRemoteDescription(description) {
			if (closed) {
				throw new Error("callClient: connection is closed");
			}
			validateSdpRelayCandidates(description.sdp);
			await pc.setRemoteDescription(description);
		},
		async addRemoteIceCandidate(candidate) {
			if (closed || !isRelayIceCandidate(candidate.candidate)) {
				return false;
			}
			await pc.addIceCandidate({
				candidate: candidate.candidate,
				sdpMid: candidate.sdpMid,
				sdpMLineIndex: candidate.sdpMLineIndex,
			});
			return true;
		},
		close() {
			if (closed) {
				return;
			}
			closed = true;
			pc.setOnIceCandidate(null);
			pc.setOnTrack?.(null);
			pc.setOnConnectionStateChange?.(null);
			pc.close();
		},
	};
}
