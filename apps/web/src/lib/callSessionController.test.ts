import { describe, expect, it } from "vitest";
import type { ClientEvent } from "../domain/protocol";
import type { CallClient } from "./callClient";
import { createCallSessionController } from "./callSessionController";

function createDeferred<T>() {
	let resolveValue: (value: T) => void = () => {};
	const promise = new Promise<T>((resolve) => {
		resolveValue = resolve;
	});
	return { promise, resolve: resolveValue };
}

function createFakeStream() {
	let stopped = false;
	const track = {
		kind: "audio",
		enabled: true,
		stop() {
			stopped = true;
		},
	} as unknown as MediaStreamTrack;
	const stream = {
		getAudioTracks: () => [track],
		getTracks: () => [track],
	} as unknown as MediaStream;
	return {
		stream,
		isStopped: () => stopped,
	};
}

function createFakeCallClient() {
	let closed = false;
	const client: CallClient = {
		attachLocalStream() {},
		async createOffer() {
			return "v=0\r\ns=offer\r\n";
		},
		async createAnswer() {
			return "v=0\r\ns=answer\r\n";
		},
		async setRemoteDescription() {},
		async addRemoteIceCandidate() {
			return true;
		},
		close() {
			closed = true;
		},
	};
	return {
		client,
		isClosed: () => closed,
	};
}

describe("createCallSessionController", () => {
	const readyEvent = (roomId: string) => ({
		type: "call.ready" as const,
		payload: {
			roomId,
			iceServers: [{ urls: "turn:127.0.0.1:3478?transport=udp" }],
			ttlSeconds: 300,
			isCaller: true,
		},
	});

	it("ignores delayed call.ready after beginRoomTransition", async () => {
		let micRequested = false;
		let clientCreated = false;
		const sent: ClientEvent[] = [];

		const controller = createCallSessionController({
			sendEvent: (e) => sent.push(e),
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			requestMicrophone: async () => {
				micRequested = true;
				return createFakeStream().stream;
			},
			createClient: () => {
				clientCreated = true;
				return createFakeCallClient().client;
			},
		});

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-old", peerNickname: "相手A", isCaller: true },
		});
		controller.beginRoomTransition();

		await controller.handleServerEvent(readyEvent("room-old"));

		expect(micRequested).toBe(false);
		expect(clientCreated).toBe(false);
		expect(sent).toHaveLength(0);
		expect(controller.activeRoomId()).toBeNull();
	});

	it("stops late getUserMedia tracks without creating PeerConnection when match.queued or match.found arrives mid-flight", async () => {
		const deferredMic = createDeferred<MediaStream>();
		const fakeStream = createFakeStream();
		let clientCreated = false;

		const controller = createCallSessionController({
			sendEvent: () => {},
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			requestMicrophone: () => deferredMic.promise,
			createClient: () => {
				clientCreated = true;
				return createFakeCallClient().client;
			},
		});

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-1", peerNickname: "相手A", isCaller: true },
		});

		const callPromise = controller.handleServerEvent(readyEvent("room-1"));

		await controller.handleServerEvent({
			type: "match.queued",
			payload: { nickname: "アリス" },
		});

		deferredMic.resolve(fakeStream.stream);
		await callPromise;

		expect(fakeStream.isStopped()).toBe(true);
		expect(clientCreated).toBe(false);
	});

	it("closes active PeerConnection and stops mic tracks when switching directly to a new match.found room", async () => {
		const fakeStream = createFakeStream();
		const fakeClient = createFakeCallClient();
		let remoteCleared = false;

		const controller = createCallSessionController({
			sendEvent: () => {},
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: (s) => {
				if (s === null) {
					remoteCleared = true;
				}
			},
			requestMicrophone: async () => fakeStream.stream,
			createClient: () => fakeClient.client,
		});

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-1", peerNickname: "相手A", isCaller: true },
		});
		await controller.handleServerEvent(readyEvent("room-1"));

		expect(fakeClient.isClosed()).toBe(false);
		expect(fakeStream.isStopped()).toBe(false);

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-2", peerNickname: "相手B", isCaller: false },
		});

		expect(fakeClient.isClosed()).toBe(true);
		expect(fakeStream.isStopped()).toBe(true);
		expect(remoteCleared).toBe(true);
		expect(controller.activeRoomId()).toBe("room-2");
	});
});
