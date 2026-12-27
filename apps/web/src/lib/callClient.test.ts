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
	const addedCandidates: RTCIceCandidateInit[] = [];
	let closed = false;

	const pc: PeerConnectionLike = {
		setOnIceCandidate(next) {
			handler = next;
		},
		async addIceCandidate(candidate) {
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

	it("rejects non-relay remote ICE candidates and rejects candidates after close", async () => {
		const fake = createFakePeerConnection();
		const client = createCallClient({
			iceServers: [turnServer],
			onRelayIceCandidate: () => {},
			createPeerConnection: fake.factory,
		});

		const rejected = await client.addRemoteIceCandidate({
			candidate:
				"candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
			sdpMid: "0",
			sdpMLineIndex: 0,
		});
		expect(rejected).toBe(false);
		expect(fake.getAddedCandidates()).toHaveLength(0);

		const accepted = await client.addRemoteIceCandidate({
			candidate:
				"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0",
			sdpMid: "0",
			sdpMLineIndex: 0,
		});
		expect(accepted).toBe(true);
		expect(fake.getAddedCandidates()).toHaveLength(1);

		client.close();
		const afterClose = await client.addRemoteIceCandidate({
			candidate:
				"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0",
			sdpMid: "0",
			sdpMLineIndex: 0,
		});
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
});
