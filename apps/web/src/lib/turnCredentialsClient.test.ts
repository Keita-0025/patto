import { afterEach, describe, expect, it, vi } from "vitest";
import {
	buildTurnCredentialsUrl,
	createTurnCredentialsClient,
	describeTurnCredentialsError,
	parseTurnCredentialsResponse,
	resolveTurnCredentialsMode,
	TurnCredentialsError,
	validateTurnServerUrl,
} from "./turnCredentialsClient";

function jsonResponse(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: { "Content-Type": "application/json" },
	});
}

describe("turnCredentialsClient", () => {
	afterEach(() => {
		vi.useRealTimers();
	});

	it("builds relative same-origin URL when apiBaseUrl is omitted and appends path when configured", () => {
		expect(buildTurnCredentialsUrl()).toBe("/api/turn-credentials");
		expect(buildTurnCredentialsUrl("   ")).toBe("/api/turn-credentials");
		expect(buildTurnCredentialsUrl("https://api.patto.example")).toBe(
			"https://api.patto.example/api/turn-credentials",
		);
		expect(buildTurnCredentialsUrl("https://api.patto.example/dev/")).toBe(
			"https://api.patto.example/dev/api/turn-credentials",
		);
		expect(
			buildTurnCredentialsUrl("https://api.patto.example/api/turn-credentials"),
		).toBe("https://api.patto.example/api/turn-credentials");

		expect(() => buildTurnCredentialsUrl("javascript:alert(1)")).toThrow(
			TurnCredentialsError,
		);
		expect(() =>
			buildTurnCredentialsUrl("https://api.patto.example?debug=1"),
		).toThrow(TurnCredentialsError);
		expect(() => buildTurnCredentialsUrl("https://api.patto.example?")).toThrow(
			TurnCredentialsError,
		);
		expect(() => buildTurnCredentialsUrl("https://api.patto.example#")).toThrow(
			TurnCredentialsError,
		);
		expect(() =>
			buildTurnCredentialsUrl("https://user:pass@api.patto.example"),
		).toThrow(TurnCredentialsError);
	});

	it("validates TURN/TURNS URLs per RFC 7065 and rejects stun or malformed URLs", () => {
		expect(
			validateTurnServerUrl("turns:turn.cloudflare.com:5349?transport=tcp"),
		).toBe("turns:turn.cloudflare.com:5349?transport=tcp");
		expect(validateTurnServerUrl("turn:[2001:db8::1]:3478?transport=udp")).toBe(
			"turn:[2001:db8::1]:3478?transport=udp",
		);

		const invalidUrls: unknown[] = [
			"stun:stun.cloudflare.com:3478",
			"stuns:stun.cloudflare.com:5349",
			"https://turn.cloudflare.com",
			"turn:",
			"turn:turn.example.com:99999",
			"turn:turn.example.com:0",
			"turn:user@turn.example.com:3478",
			"turn:turn.example.com:3478/evil",
			"turn:turn.example.com#frag",
			"turn:turn.example.com:3478?foo=bar",
			"turn:turn.example.com?",
			"turn:[unclosed",
			"turn:[not-an-ipv6]:3478",
			"turn:[::1%eth0]:3478",
			"turn:[2001:db8::1]bad",
			"turn:host with space:3478",
			"turn:host\u00a0name:3478",
			"",
			123,
		];
		for (const candidate of invalidUrls) {
			expect(() => validateTurnServerUrl(candidate)).toThrow(
				TurnCredentialsError,
			);
		}
	});

	it("parses valid response, clones iceServers, and strips unexpected fields", () => {
		const raw = {
			iceServers: [
				{
					urls: [
						"turns:turn.cloudflare.com:5349?transport=tcp",
						"turn:turn.cloudflare.com:3478?transport=udp",
					],
					username: "ephemeral-user-1",
					credential: "ephemeral-pass-1",
					extra: "ignored",
				},
			],
			ttlSeconds: 300,
			debugSecret: "must-not-be-kept",
		};

		const parsed = parseTurnCredentialsResponse(raw);
		expect(parsed).toEqual({
			iceServers: [
				{
					urls: [
						"turns:turn.cloudflare.com:5349?transport=tcp",
						"turn:turn.cloudflare.com:3478?transport=udp",
					],
					username: "ephemeral-user-1",
					credential: "ephemeral-pass-1",
				},
			],
			ttlSeconds: 300,
		});

		raw.iceServers[0]?.urls.push("stun:mutated.example:3478");
		expect(parsed.iceServers[0]?.urls).toHaveLength(2);
	});

	it("rejects stun servers, missing credentials, sparse arrays, inherited props, and out-of-range TTL without leaking secret values", () => {
		const validServer = {
			urls: "turns:turn.cloudflare.com:5349?transport=tcp",
			username: "u-1",
			credential: "secret-credential-xyz",
		};

		expect(
			parseTurnCredentialsResponse({
				iceServers: [validServer],
				ttlSeconds: 60,
			}).ttlSeconds,
		).toBe(60);
		expect(
			parseTurnCredentialsResponse({
				iceServers: [validServer],
				ttlSeconds: 600,
			}).ttlSeconds,
		).toBe(600);

		const sparseServers = new Array<unknown>(2);
		sparseServers[1] = validServer;
		const inheritedPayload = Object.create({
			iceServers: [validServer],
			ttlSeconds: 300,
		});

		const invalidPayloads: unknown[] = [
			null,
			{},
			inheritedPayload,
			{ iceServers: [], ttlSeconds: 300 },
			{ iceServers: sparseServers, ttlSeconds: 300 },
			{
				iceServers: [
					{
						urls: [
							"turns:turn.cloudflare.com:5349?transport=tcp",
							"stun:stun.cloudflare.com:3478",
						],
						username: "u-1",
						credential: "secret-credential-xyz",
					},
				],
				ttlSeconds: 300,
			},
			{
				iceServers: [{ ...validServer, username: "" }],
				ttlSeconds: 300,
			},
			{
				iceServers: [{ ...validServer, username: "   " }],
				ttlSeconds: 300,
			},
			{
				iceServers: [{ ...validServer, credential: "" }],
				ttlSeconds: 300,
			},
			{
				iceServers: [{ urls: validServer.urls, username: "u-1" }],
				ttlSeconds: 300,
			},
			{ iceServers: [validServer], ttlSeconds: 59 },
			{ iceServers: [validServer], ttlSeconds: 601 },
			{ iceServers: [validServer], ttlSeconds: 120.5 },
			{ iceServers: [validServer], ttlSeconds: Number.NaN },
			{ iceServers: [validServer], ttlSeconds: "300" },
		];

		for (const payload of invalidPayloads) {
			let thrown: unknown = null;
			try {
				parseTurnCredentialsResponse(payload);
			} catch (err) {
				thrown = err;
			}
			expect(thrown).toBeInstanceOf(TurnCredentialsError);
			expect((thrown as TurnCredentialsError).code).toBe("invalid_response");
			expect((thrown as Error).message).not.toContain("secret-credential-xyz");
		}
	});

	it("sends POST with no-store, credentials omit, and roomId/userId without caching across calls", async () => {
		const calls: Array<{ url: string; init: RequestInit | undefined }> = [];
		let issueCount = 0;

		const fetchImpl: typeof fetch = async (input, init) => {
			calls.push({ url: String(input), init });
			issueCount += 1;
			return jsonResponse({
				iceServers: [
					{
						urls: "turns:turn.cloudflare.com:5349?transport=tcp",
						username: `user-${issueCount}`,
						credential: `cred-${issueCount}`,
					},
				],
				ttlSeconds: 180,
			});
		};

		const client = createTurnCredentialsClient({
			apiBaseUrl: "https://api.patto.example/dev",
			fetchImpl,
		});

		const first = await client.fetchCredentials({
			roomId: "room-1",
			userId: "guest-1",
		});
		const second = await client.fetchCredentials({
			roomId: "room-1",
			userId: "guest-1",
		});

		expect(calls).toHaveLength(2);
		expect(calls[0]?.url).toBe(
			"https://api.patto.example/dev/api/turn-credentials",
		);
		expect(calls[0]?.init?.method).toBe("POST");
		expect(calls[0]?.init?.cache).toBe("no-store");
		expect(calls[0]?.init?.credentials).toBe("omit");
		expect(JSON.parse(String(calls[0]?.init?.body))).toEqual({
			roomId: "room-1",
			userId: "guest-1",
		});
		expect(first.iceServers[0]?.credential).toBe("cred-1");
		expect(second.iceServers[0]?.credential).toBe("cred-2");
	});

	it("invokes default globalThis.fetch with globalThis receiver to avoid Illegal invocation in browsers", async () => {
		const originalFetch = globalThis.fetch;
		try {
			globalThis.fetch = function receiverStrictFetch(this: unknown) {
				if (this !== globalThis) {
					throw new TypeError("Illegal invocation");
				}
				return Promise.resolve(
					jsonResponse({
						iceServers: [
							{
								urls: "turns:turn.cloudflare.com:5349?transport=tcp",
								username: "browser-u",
								credential: "browser-c",
							},
						],
						ttlSeconds: 300,
					}),
				);
			} as typeof fetch;

			const client = createTurnCredentialsClient();
			const result = await client.fetchCredentials({
				roomId: "room-browser",
				userId: "guest-browser",
			});
			expect(result.iceServers[0]?.username).toBe("browser-u");
		} finally {
			globalThis.fetch = originalFetch;
		}
	});

	it("rejects empty roomId/userId before issuing network requests and hides raw HTTP error bodies", async () => {
		let fetched = false;
		const client = createTurnCredentialsClient({
			fetchImpl: async () => {
				fetched = true;
				return new Response("internal-turn-raw-body-leak", { status: 503 });
			},
		});

		await expect(
			client.fetchCredentials({ roomId: "  ", userId: "guest-1" }),
		).rejects.toMatchObject({ code: "invalid_request" });
		await expect(
			client.fetchCredentials({ roomId: "room-1", userId: "" }),
		).rejects.toMatchObject({ code: "invalid_request" });
		expect(fetched).toBe(false);

		let httpErr: unknown = null;
		try {
			await client.fetchCredentials({ roomId: "room-1", userId: "guest-1" });
		} catch (err) {
			httpErr = err;
		}
		expect(httpErr).toBeInstanceOf(TurnCredentialsError);
		expect((httpErr as TurnCredentialsError).code).toBe("http_error");
		expect((httpErr as TurnCredentialsError).status).toBe(503);
		expect((httpErr as Error).message).not.toContain(
			"internal-turn-raw-body-leak",
		);
		expect(describeTurnCredentialsError(httpErr)).toContain(
			"通話サーバーの準備に失敗しました",
		);
		expect(describeTurnCredentialsError(httpErr)).not.toContain("503");

		const badJsonClient = createTurnCredentialsClient({
			fetchImpl: async () => new Response("{not-json", { status: 200 }),
		});
		await expect(
			badJsonClient.fetchCredentials({ roomId: "room-1", userId: "guest-1" }),
		).rejects.toMatchObject({ code: "invalid_response" });
	});

	it("cancels unread response body and aborts internal signal on non-2xx HTTP errors while preserving status", async () => {
		let streamCancelled = false;
		let capturedSignal: AbortSignal | undefined;
		const streamingErrorClient = createTurnCredentialsClient({
			fetchImpl: async (_input, init) => {
				capturedSignal = init?.signal ?? undefined;
				const body = new ReadableStream<Uint8Array>({
					cancel() {
						streamCancelled = true;
					},
				});
				return new Response(body, { status: 503 });
			},
		});

		await expect(
			streamingErrorClient.fetchCredentials({
				roomId: "room-http-err",
				userId: "guest-1",
			}),
		).rejects.toMatchObject({ code: "http_error", status: 503 });
		expect(streamCancelled).toBe(true);
		expect(capturedSignal?.aborted).toBe(true);

		let rejectingCancelCalled = false;
		let secondSignal: AbortSignal | undefined;
		const rejectingCancelClient = createTurnCredentialsClient({
			fetchImpl: async (_input, init) => {
				secondSignal = init?.signal ?? undefined;
				return {
					ok: false,
					status: 502,
					body: {
						cancel() {
							rejectingCancelCalled = true;
							return Promise.reject(new Error("cancel failed"));
						},
					},
				} as unknown as Response;
			},
		});

		await expect(
			rejectingCancelClient.fetchCredentials({
				roomId: "room-http-err-2",
				userId: "guest-1",
			}),
		).rejects.toMatchObject({ code: "http_error", status: 502 });
		expect(rejectingCancelCalled).toBe(true);
		expect(secondSignal?.aborted).toBe(true);
	});

	it("aborts in-flight fetch and hanging response.json() on AbortSignal or timeout without misclassifying abort as timeout", async () => {
		vi.useFakeTimers();

		const capturedSignals: Array<AbortSignal | undefined> = [];
		const hangingFetch: typeof fetch = (_input, init) =>
			new Promise((_resolve, reject) => {
				capturedSignals.push(init?.signal ?? undefined);
				init?.signal?.addEventListener("abort", () => {
					reject(new DOMException("Aborted", "AbortError"));
				});
			});

		const client = createTurnCredentialsClient({
			timeoutMs: 1200,
			fetchImpl: hangingFetch,
		});

		const preAborted = new AbortController();
		preAborted.abort();
		await expect(
			client.fetchCredentials({
				roomId: "room-1",
				userId: "guest-1",
				signal: preAborted.signal,
			}),
		).rejects.toMatchObject({ code: "aborted" });
		expect(capturedSignals).toHaveLength(0);

		const manualAbort = new AbortController();
		const abortedPromise = client.fetchCredentials({
			roomId: "room-1",
			userId: "guest-1",
			signal: manualAbort.signal,
		});
		const abortedExpectation = expect(abortedPromise).rejects.toMatchObject({
			code: "aborted",
		});
		manualAbort.abort();
		await vi.advanceTimersByTimeAsync(1500);
		await abortedExpectation;
		expect(capturedSignals[0]?.aborted).toBe(true);

		const timeoutPromise = client.fetchCredentials({
			roomId: "room-2",
			userId: "guest-1",
		});
		const timeoutExpectation = expect(timeoutPromise).rejects.toMatchObject({
			code: "timeout",
		});
		await vi.advanceTimersByTimeAsync(1200);
		await timeoutExpectation;
		expect(capturedSignals[1]?.aborted).toBe(true);

		const hangingJsonClient = createTurnCredentialsClient({
			timeoutMs: 500,
			fetchImpl: async () =>
				({
					ok: true,
					status: 200,
					json: () => new Promise<never>(() => {}),
				}) as unknown as Response,
		});
		const hangingJsonPromise = hangingJsonClient.fetchCredentials({
			roomId: "room-3",
			userId: "guest-1",
		});
		const hangingJsonExpectation = expect(
			hangingJsonPromise,
		).rejects.toMatchObject({ code: "timeout" });
		await vi.advanceTimersByTimeAsync(500);
		await hangingJsonExpectation;

		expect(
			describeTurnCredentialsError(
				new TurnCredentialsError("timeout", "timed out"),
			),
		).toContain("タイムアウト");
	});

	it("resolves TURN credentials mode safely with auto fallback", () => {
		expect(resolveTurnCredentialsMode(undefined)).toBe("auto");
		expect(resolveTurnCredentialsMode("")).toBe("auto");
		expect(resolveTurnCredentialsMode("http")).toBe("http");
		expect(resolveTurnCredentialsMode(" HTTP ")).toBe("http");
		expect(resolveTurnCredentialsMode("ws")).toBe("ws");
		expect(resolveTurnCredentialsMode("unknown")).toBe("auto");
	});
});
