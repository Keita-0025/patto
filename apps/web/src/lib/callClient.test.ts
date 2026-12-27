import { describe, expect, it } from "vitest";
import {
	createCallClient,
	type PeerConnectionLike,
	type RelayIceCandidatePayload,
} from "./callClient";

function createFakePeerConnection() {
	let capturedConfig: RTCConfiguration | null = null;
	let handler: ((event: { candidate: RTCIceCandidate | null }) => void) | null =
		null;
	let remoteDescription: RTCSessionDescriptionInit | null = null;
	const addedCandidates: RTCIceCandidateInit[] = [];
	let closed = false;

	const pc: PeerConnectionLike = {
		setOnIceCandidate(next) {
			handler = next;
		},
		async setRemoteDescription(description) {
			remoteDescription = description;
		},
		async addIceCandidate(candidate) {
			if (!remoteDescription) {
				throw new Error("InvalidStateError: remote description is not set");
			}
			addedCandidates.push(candidate);
		},
		close() {
			closed = true;
		},
	};

	return {
		factory(config: RTCConfiguration) {
			capturedConfig = config;
			return pc;
		},
		emitCandidate(candidate: string | null) {
			handler?.({
				candidate:
					candidate === null
						? null
						: ({
								candidate,
								sdpMid: "0",
								sdpMLineIndex: 0,
							} as RTCIceCandidate),
			});
		},
		getConfig: () => capturedConfig,
		getRemoteDescription: () => remoteDescription,
		getAddedCandidates: () => addedCandidates,
		isClosed: () => closed,
	};
}

describe("createCallClient", () => {
	const turnServer: RTCIceServer = {
		urls: "turns:turn.cloudflare.com:5349?transport=tcp",
		username: "u",
		credential: "c",
	};

	it("forces iceTransportPolicy to relay and drops non-relay outgoing ICE candidates", () => {
		const fake = createFakePeerConnection();
		const forwarded: RelayIceCandidatePayload[] = [];
		const inputServers: RTCIceServer[] = [{ ...turnServer }];

		const client = createCallClient({
			iceServers: inputServers,
			onRelayIceCandidate: (c) => forwarded.push(c),
			createPeerConnection: fake.factory,
		});

		inputServers[0] = { urls: "stun:mutated.example.com:3478" };
		expect(fake.getConfig()?.iceTransportPolicy).toBe("relay");
		expect(fake.getConfig()?.iceServers?.[0]?.urls).toBe(turnServer.urls);

		fake.emitCandidate(
			"candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
		);
		fake.emitCandidate(
			"candidate:2 1 udp 1686052607 198.51.100.42 54321 typ srflx raddr 0.0.0.0 rport 0",
		);
		fake.emitCandidate(
			"candidate:3 1 udp 1853824767 198.51.100.99 54321 typ prflx raddr 0.0.0.0 rport 0",
		);
		fake.emitCandidate(
			"candidate:5 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 198.51.100.42 rport 54321",
		);
		fake.emitCandidate(
			"candidate:6 1 udp 1677729535 ::ffff:c0a8:101 54321 typ relay raddr :: rport 0",
		);
		fake.emitCandidate(null);
		fake.emitCandidate(
			"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0",
		);

		expect(forwarded).toEqual([
			{
				candidate:
					"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0",
				sdpMid: "0",
				sdpMLineIndex: 0,
			},
		]);

		client.close();
		expect(fake.isClosed()).toBe(true);
	});

	it("requires remote description before adding relay candidates and rejects non-relay/closed candidates", async () => {
		const fake = createFakePeerConnection();
		const client = createCallClient({
			iceServers: [turnServer],
			onRelayIceCandidate: () => {},
			createPeerConnection: fake.factory,
		});

		const validRelay: RelayIceCandidatePayload = {
			candidate:
				"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0",
			sdpMid: "0",
			sdpMLineIndex: 0,
		};

		await expect(client.addRemoteIceCandidate(validRelay)).rejects.toThrow(
			/InvalidStateError/,
		);

		await client.setRemoteDescription({ type: "offer", sdp: "v=0\r\n" });
		expect(fake.getRemoteDescription()).toEqual({
			type: "offer",
			sdp: "v=0\r\n",
		});

		const rejected = await client.addRemoteIceCandidate({
			candidate:
				"candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
			sdpMid: "0",
			sdpMLineIndex: 0,
		});
		expect(rejected).toBe(false);
		expect(fake.getAddedCandidates()).toHaveLength(0);

		const accepted = await client.addRemoteIceCandidate(validRelay);
		expect(accepted).toBe(true);
		expect(fake.getAddedCandidates()).toHaveLength(1);

		client.close();
		await expect(
			client.setRemoteDescription({ type: "answer", sdp: "v=0\r\n" }),
		).rejects.toThrow(/closed/);
		const afterClose = await client.addRemoteIceCandidate(validRelay);
		expect(afterClose).toBe(false);
		expect(fake.getAddedCandidates()).toHaveLength(1);
	});

	it("rejects stun servers, empty host turn URLs, and empty iceServers", () => {
		const fake = createFakePeerConnection();
		expect(() =>
			createCallClient({
				iceServers: [],
				onRelayIceCandidate: () => {},
				createPeerConnection: fake.factory,
			}),
		).toThrow(/at least one TURN server/);

		expect(() =>
			createCallClient({
				iceServers: [{ urls: "stun:stun.cloudflare.com:3478" }],
				onRelayIceCandidate: () => {},
				createPeerConnection: fake.factory,
			}),
		).toThrow(/non-TURN iceServer/);

		expect(() =>
			createCallClient({
				iceServers: [{ urls: "turn:" }],
				onRelayIceCandidate: () => {},
				createPeerConnection: fake.factory,
			}),
		).toThrow(/missing host/);
	});

	it("creates SDP offer/answer, attaches audio tracks, and forwards connection state", async () => {
		const addedTracks: unknown[] = [];
		let localDesc: RTCSessionDescriptionInit | null = null;
		const stateHandlers: Array<(state: RTCPeerConnectionState) => void> = [];
		const seenStates: RTCPeerConnectionState[] = [];

		const pc: PeerConnectionLike = {
			setOnIceCandidate() {},
			async setRemoteDescription() {},
			async addIceCandidate() {},
			addTrack(track) {
				addedTracks.push(track);
			},
			async createOffer() {
				return { type: "offer", sdp: "v=0\r\ns=offer\r\n" };
			},
			async createAnswer() {
				return { type: "answer", sdp: "v=0\r\ns=answer\r\n" };
			},
			async setLocalDescription(desc) {
				localDesc = desc;
			},
			setOnConnectionStateChange(cb) {
				stateHandlers.length = 0;
				if (cb) {
					stateHandlers.push(cb);
				}
			},
			close() {},
		};

		const client = createCallClient({
			iceServers: [turnServer],
			onRelayIceCandidate: () => {},
			onConnectionStateChange: (s) => seenStates.push(s),
			createPeerConnection: () => pc,
		});

		const fakeTrack = { kind: "audio" } as MediaStreamTrack;
		const fakeStream = {
			getAudioTracks: () => [fakeTrack],
		} as MediaStream;

		client.attachLocalStream(fakeStream);
		expect(addedTracks).toEqual([fakeTrack]);

		const offerSdp = await client.createOffer();
		expect(offerSdp).toBe("v=0\r\ns=offer\r\n");
		expect(localDesc).toEqual({ type: "offer", sdp: "v=0\r\ns=offer\r\n" });

		const answerSdp = await client.createAnswer();
		expect(answerSdp).toBe("v=0\r\ns=answer\r\n");

		stateHandlers[0]?.("connected");
		expect(seenStates).toEqual(["connected"]);

		client.close();
		stateHandlers[0]?.("failed");
		expect(seenStates).toEqual(["connected"]);
	});

	it("rejects non-relay a=candidate lines embedded in SDP and unclosed IPv6 TURN host", async () => {
		const fake = createFakePeerConnection();
		expect(() =>
			createCallClient({
				iceServers: [{ urls: "turn:[unclosed" }],
				onRelayIceCandidate: () => {},
				createPeerConnection: fake.factory,
			}),
		).toThrow(/invalid IPv6 host/);

		const client = createCallClient({
			iceServers: [turnServer],
			onRelayIceCandidate: () => {},
			createPeerConnection: fake.factory,
		});

		await expect(
			client.setRemoteDescription({
				type: "offer",
				sdp: "v=0\r\na=candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0\r\n",
			}),
		).rejects.toThrow(/non-relay candidate in SDP/);

		await expect(
			client.setRemoteDescription({
				type: "offer",
				sdp: "v=0\r\na=candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0\r\n",
			}),
		).resolves.toBeUndefined();
	});
});
