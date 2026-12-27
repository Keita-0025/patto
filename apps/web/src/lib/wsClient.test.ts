import { describe, expect, it } from "vitest";
import { createWsClient, type WebSocketLike } from "./wsClient";

function createFakeWebSocket() {
	let connectedUrl = "";
	let state = 0;
	const sent: string[] = [];
	let closedArgs: { code?: number; reason?: string } | null = null;
	let openHandler: (() => void) | null = null;
	let messageHandler: ((data: unknown) => void) | null = null;
	let closeHandler: ((code: number, reason: string) => void) | null = null;
	let errorHandler: (() => void) | null = null;

	const socket: WebSocketLike = {
		get readyState() {
			return state;
		},
		send(payload) {
			sent.push(payload);
		},
		close(code, reason) {
			state = 3;
			closedArgs = { code, reason };
		},
		onOpen(handler) {
			openHandler = handler;
		},
		onMessage(handler) {
			messageHandler = handler;
		},
		onClose(handler) {
			closeHandler = handler;
		},
		onError(handler) {
			errorHandler = handler;
		},
	};

	return {
		factory(url: string) {
			connectedUrl = url;
			return socket;
		},
		triggerOpen() {
			state = 1;
			openHandler?.();
		},
		triggerMessage(data: unknown) {
			messageHandler?.(data);
		},
		triggerClose(code: number, reason: string) {
			state = 3;
			closeHandler?.(code, reason);
		},
		triggerError() {
			errorHandler?.();
		},
		getUrl: () => connectedUrl,
		getSent: () => sent,
		getClosedArgs: () => closedArgs,
	};
}

describe("createWsClient", () => {
	it("rejects non-WebSocket schemes and plaintext ws: for remote hosts", () => {
		expect(() => createWsClient("https://example.com/ws")).toThrow(
			/unsupported protocol/,
		);
		expect(() => createWsClient("http://example.com/ws")).toThrow(
			/unsupported protocol/,
		);
		expect(() => createWsClient("ws://example.com/ws")).toThrow(
			/only permitted for localhost/,
		);
	});

	it("connects via wss: and ws://localhost, forwards string messages, and ignores non-string frames", () => {
		const fake = createFakeWebSocket();
		let opened = false;
		const received: string[] = [];
		let closedEvent: { code: number; reason: string } | null = null;

		const client = createWsClient(
			"wss://ws.patto.example/chat",
			{
				onOpen: () => {
					opened = true;
				},
				onMessage: (data) => received.push(data),
				onClose: (code, reason) => {
					closedEvent = { code, reason };
				},
			},
			{ createWebSocket: fake.factory },
		);

		expect(fake.getUrl()).toBe("wss://ws.patto.example/chat");
		expect(client.readyState()).toBe(0);

		fake.triggerOpen();
		expect(opened).toBe(true);
		expect(client.readyState()).toBe(1);

		client.send('{"type":"ping"}');
		expect(fake.getSent()).toEqual(['{"type":"ping"}']);

		fake.triggerMessage('{"type":"pong"}');
		fake.triggerMessage(new Uint8Array([1, 2, 3]));
		expect(received).toEqual(['{"type":"pong"}']);

		client.close(1000, "done");
		expect(fake.getClosedArgs()).toEqual({ code: 1000, reason: "done" });
		fake.triggerClose(1000, "done");
		expect(closedEvent).toEqual({ code: 1000, reason: "done" });

		const localFake = createFakeWebSocket();
		createWsClient(
			"ws://127.0.0.1:8080/ws",
			{},
			{ createWebSocket: localFake.factory },
		);
		expect(localFake.getUrl()).toBe("ws://127.0.0.1:8080/ws");
	});
});
