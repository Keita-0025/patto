export interface WsClientHandlers {
	onOpen?: () => void;
	onMessage?: (data: string) => void;
	onClose?: (code: number, reason: string) => void;
	onError?: () => void;
}

export interface WebSocketLike {
	readonly readyState: number;
	send(payload: string): void;
	close(code?: number, reason?: string): void;
	onOpen(handler: () => void): void;
	onMessage(handler: (data: unknown) => void): void;
	onClose(handler: (code: number, reason: string) => void): void;
	onError(handler: () => void): void;
}

export type WebSocketFactory = (url: string) => WebSocketLike;

export interface WsClientOptions {
	createWebSocket?: WebSocketFactory;
}

export interface WsClient {
	send(payload: string): void;
	close(code?: number, reason?: string): void;
	readyState(): number;
}

function isLocalhost(hostname: string): boolean {
	return (
		hostname === "localhost" || hostname === "127.0.0.1" || hostname === "[::1]"
	);
}

function createBrowserWebSocket(url: string): WebSocketLike {
	const socket = new WebSocket(url);
	return {
		get readyState() {
			return socket.readyState;
		},
		send(payload) {
			socket.send(payload);
		},
		close(code, reason) {
			socket.close(code, reason);
		},
		onOpen(handler) {
			socket.addEventListener("open", () => handler());
		},
		onMessage(handler) {
			socket.addEventListener("message", (event) => handler(event.data));
		},
		onClose(handler) {
			socket.addEventListener("close", (event) =>
				handler(event.code, event.reason),
			);
		},
		onError(handler) {
			socket.addEventListener("error", () => handler());
		},
	};
}

export function createWsClient(
	url: string,
	handlers: WsClientHandlers = {},
	options: WsClientOptions = {},
): WsClient {
	const parsed = new URL(url);
	if (parsed.protocol !== "wss:" && parsed.protocol !== "ws:") {
		throw new Error(`wsClient: unsupported protocol (${parsed.protocol})`);
	}
	if (parsed.protocol === "ws:" && !isLocalhost(parsed.hostname)) {
		throw new Error("wsClient: plaintext ws: is only permitted for localhost");
	}

	const factory: WebSocketFactory =
		options.createWebSocket ?? createBrowserWebSocket;
	const socket = factory(parsed.toString());

	socket.onOpen(() => {
		handlers.onOpen?.();
	});
	socket.onMessage((data) => {
		if (typeof data === "string") {
			handlers.onMessage?.(data);
		}
	});
	socket.onClose((code, reason) => {
		handlers.onClose?.(code, reason);
	});
	socket.onError(() => {
		handlers.onError?.();
	});

	return {
		send(payload: string) {
			socket.send(payload);
		},
		close(code?: number, reason?: string) {
			socket.close(code, reason);
		},
		readyState() {
			return socket.readyState;
		},
	};
}
