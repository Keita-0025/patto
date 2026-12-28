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

	it("fetches ephemeral TURN credentials over HTTP when call.ready iceServers is empty or mode is http", async () => {
		const fakeStream = createFakeStream();
		const fakeClient = createFakeCallClient();
		const fetchedRequests: Array<{ roomId: string; userId: string }> = [];
		const clientIceServers: RTCIceServer[][] = [];

		const controller = createCallSessionController({
			sendEvent: () => {},
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			requestMicrophone: async () => fakeStream.stream,
			createClient: (options) => {
				clientIceServers.push(options.iceServers);
				return fakeClient.client;
			},
			fetchTurnCredentials: async ({ roomId, userId }) => {
				fetchedRequests.push({ roomId, userId });
				return {
					iceServers: [
						{
							urls: "turns:turn.cloudflare.com:5349?transport=tcp",
							username: "ephemeral-u",
							credential: "ephemeral-c",
						},
					],
					ttlSeconds: 300,
				};
			},
		});

		await controller.handleServerEvent({
			type: "session.ready",
			payload: { userId: "guest-user-1" },
		});
		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-prod", peerNickname: "相手C", isCaller: true },
		});
		await controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-prod",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: true,
			},
		});

		expect(fetchedRequests).toEqual([
			{ roomId: "room-prod", userId: "guest-user-1" },
		]);
		expect(clientIceServers).toEqual([
			[
				{
					urls: "turns:turn.cloudflare.com:5349?transport=tcp",
					username: "ephemeral-u",
					credential: "ephemeral-c",
				},
			],
		]);

		const httpModeRequests: Array<{ roomId: string; userId: string }> = [];
		const httpModeServers: RTCIceServer[][] = [];
		const httpModeController = createCallSessionController({
			sendEvent: () => {},
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			turnCredentialsMode: "http",
			requestMicrophone: async () => createFakeStream().stream,
			createClient: (options) => {
				httpModeServers.push(options.iceServers);
				return createFakeCallClient().client;
			},
			fetchTurnCredentials: async ({ roomId, userId }) => {
				httpModeRequests.push({ roomId, userId });
				return {
					iceServers: [
						{
							urls: "turns:http-only.turn.example:5349?transport=tcp",
							username: "http-u",
							credential: "http-c",
						},
					],
					ttlSeconds: 180,
				};
			},
		});

		await httpModeController.handleServerEvent({
			type: "session.ready",
			payload: { userId: "guest-user-2" },
		});
		await httpModeController.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-http", peerNickname: "相手D", isCaller: true },
		});
		await httpModeController.handleServerEvent(readyEvent("room-http"));

		expect(httpModeRequests).toEqual([
			{ roomId: "room-http", userId: "guest-user-2" },
		]);
		expect(httpModeServers[0]?.[0]?.urls).toBe(
			"turns:http-only.turn.example:5349?transport=tcp",
		);
	});

	it("aborts in-flight TURN credential fetch on room switch or call end without leaking mic or PeerConnection", async () => {
		const deferredCreds = createDeferred<{
			iceServers: Array<{
				urls: string;
				username: string;
				credential: string;
			}>;
			ttlSeconds: number;
		}>();
		let capturedSignal: AbortSignal | undefined;
		let micRequested = false;
		let clientCreated = false;
		const sent: ClientEvent[] = [];
		const failedMessages: string[] = [];

		const controller = createCallSessionController({
			sendEvent: (event) => sent.push(event),
			onCallConnected: () => {},
			onCallFailed: (msg) => failedMessages.push(msg),
			onRemoteStream: () => {},
			requestMicrophone: async () => {
				micRequested = true;
				return createFakeStream().stream;
			},
			createClient: () => {
				clientCreated = true;
				return createFakeCallClient().client;
			},
			fetchTurnCredentials: ({ signal }) => {
				capturedSignal = signal;
				return deferredCreds.promise;
			},
		});

		await controller.handleServerEvent({
			type: "session.ready",
			payload: { userId: "guest-race" },
		});
		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-1", peerNickname: "相手A", isCaller: true },
		});

		const callPromise = controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-1",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: true,
			},
		});

		expect(capturedSignal?.aborted).toBe(false);

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-2", peerNickname: "相手B", isCaller: false },
		});
		expect(capturedSignal?.aborted).toBe(true);

		deferredCreds.resolve({
			iceServers: [
				{
					urls: "turns:turn.cloudflare.com:5349?transport=tcp",
					username: "late-u",
					credential: "late-c",
				},
			],
			ttlSeconds: 300,
		});
		await callPromise;

		expect(micRequested).toBe(false);
		expect(clientCreated).toBe(false);
		expect(sent).toHaveLength(0);
		expect(failedMessages).toHaveLength(0);
		expect(controller.activeRoomId()).toBe("room-2");
	});

	it("returns safely to chat with Japanese error message without leaking raw token/error when TURN fetch fails", async () => {
		let micRequested = false;
		let clientCreated = false;
		const sent: ClientEvent[] = [];
		const failedMessages: string[] = [];

		const controller = createCallSessionController({
			sendEvent: (event) => sent.push(event),
			onCallConnected: () => {},
			onCallFailed: (msg) => failedMessages.push(msg),
			onRemoteStream: () => {},
			requestMicrophone: async () => {
				micRequested = true;
				return createFakeStream().stream;
			},
			createClient: () => {
				clientCreated = true;
				return createFakeCallClient().client;
			},
			fetchTurnCredentials: async () => {
				throw new Error("raw-secret-token-should-never-surface");
			},
		});

		await controller.handleServerEvent({
			type: "session.ready",
			payload: { userId: "guest-err" },
		});
		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-err", peerNickname: "相手E", isCaller: true },
		});
		await controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-err",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: true,
			},
		});

		expect(micRequested).toBe(false);
		expect(clientCreated).toBe(false);
		expect(sent).toEqual([
			{ type: "call.end", payload: { roomId: "room-err" } },
		]);
		expect(failedMessages).toHaveLength(1);
		expect(failedMessages[0]).toContain("通話サーバーの準備に失敗しました");
		expect(failedMessages[0]).not.toContain("raw-secret-token");
		expect(controller.activeRoomId()).toBe("room-err");
	});

	it("buffers early webrtc.offer and webrtc.ice arriving during HTTP TURN fetch and flushes after setRemoteDescription", async () => {
		const deferredCreds = createDeferred<{
			iceServers: Array<{
				urls: string;
				username: string;
				credential: string;
			}>;
			ttlSeconds: number;
		}>();
		const sent: ClientEvent[] = [];
		const addedIce: string[] = [];
		const fakeStream = createFakeStream();
		const fakeClient: CallClient = {
			...createFakeCallClient().client,
			async addRemoteIceCandidate(candidate) {
				addedIce.push(candidate.candidate);
				return true;
			},
		};
		let fetchCount = 0;

		const controller = createCallSessionController({
			sendEvent: (event) => sent.push(event),
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			requestMicrophone: async () => fakeStream.stream,
			createClient: () => fakeClient,
			fetchTurnCredentials: () => {
				fetchCount += 1;
				return deferredCreds.promise;
			},
		});

		await controller.handleServerEvent({
			type: "session.ready",
			payload: { userId: "guest-callee" },
		});
		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-offer", peerNickname: "相手F", isCaller: false },
		});

		const readyPromise = controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-offer",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: false,
			},
		});

		await controller.handleServerEvent({
			type: "webrtc.offer",
			payload: { roomId: "room-offer", sdp: "v=0\r\ns=remote-offer\r\n" },
		});
		await controller.handleServerEvent({
			type: "webrtc.ice",
			payload: {
				roomId: "room-offer",
				candidate:
					"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0",
				sdpMid: "0",
				sdpMLineIndex: 0,
			},
		});
		await controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-offer",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: false,
			},
		});

		deferredCreds.resolve({
			iceServers: [
				{
					urls: "turns:turn.cloudflare.com:5349?transport=tcp",
					username: "callee-u",
					credential: "callee-c",
				},
			],
			ttlSeconds: 300,
		});
		await readyPromise;

		expect(fetchCount).toBe(1);
		expect(addedIce).toEqual([
			"candidate:4 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0",
		]);
		expect(sent).toEqual([
			{
				type: "webrtc.answer",
				payload: { roomId: "room-offer", sdp: "v=0\r\ns=answer\r\n" },
			},
		]);
	});

	it("aborts in-flight HTTP TURN fetch on call.ended and supports getUserId fallback", async () => {
		const deferredCreds = createDeferred<{
			iceServers: Array<{
				urls: string;
				username: string;
				credential: string;
			}>;
			ttlSeconds: number;
		}>();
		const capturedSignals: Array<AbortSignal | undefined> = [];
		const seenUserIds: string[] = [];
		let clientCreated = false;

		const controller = createCallSessionController({
			sendEvent: () => {},
			onCallConnected: () => {},
			onCallFailed: () => {},
			onRemoteStream: () => {},
			getUserId: () => "fallback-guest-id",
			requestMicrophone: async () => createFakeStream().stream,
			createClient: () => {
				clientCreated = true;
				return createFakeCallClient().client;
			},
			fetchTurnCredentials: ({ userId, signal }) => {
				seenUserIds.push(userId);
				capturedSignals.push(signal);
				return deferredCreds.promise;
			},
		});

		await controller.handleServerEvent({
			type: "match.found",
			payload: { roomId: "room-end", peerNickname: "相手G", isCaller: true },
		});

		const readyPromise = controller.handleServerEvent({
			type: "call.ready",
			payload: {
				roomId: "room-end",
				iceServers: [],
				ttlSeconds: 300,
				isCaller: true,
			},
		});

		await controller.handleServerEvent({
			type: "call.ended",
			payload: { roomId: "room-end", reason: "ended" },
		});
		expect(capturedSignals[0]?.aborted).toBe(true);

		deferredCreds.resolve({
			iceServers: [
				{
					urls: "turns:turn.cloudflare.com:5349?transport=tcp",
					username: "late-u",
					credential: "late-c",
				},
			],
			ttlSeconds: 300,
		});
		await readyPromise;

		expect(seenUserIds).toEqual(["fallback-guest-id"]);
		expect(clientCreated).toBe(false);
	});
});
