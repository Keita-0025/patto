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
}

export type PeerConnectionFactory = (
	config: RTCConfiguration,
) => PeerConnectionLike;

export interface CallClientOptions {
	iceServers: RTCIceServer[];
	onRelayIceCandidate: (candidate: RelayIceCandidatePayload) => void;
	createPeerConnection?: PeerConnectionFactory;
}

export interface CallClient {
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
	const host = hostPart.startsWith("[")
		? hostPart.slice(1, hostPart.indexOf("]"))
		: (hostPart.split(":")[0] ?? "");
	if (host === "") {
		throw new Error(`callClient: TURN iceServer missing host (${raw})`);
	}
	return trimmed;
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

	return {
		async setRemoteDescription(description) {
			if (closed) {
				throw new Error("callClient: connection is closed");
			}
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
			pc.close();
		},
	};
}
