import { describe, expect, it } from "vitest";
import {
	countCodePoints,
	isWithinCodePointLimit,
	MAX_CHAT_MESSAGE_LENGTH,
	MAX_NICKNAME_LENGTH,
	MAX_REPORT_REASON_LENGTH,
	parseServerEvent,
	serializeClientEvent,
} from "./protocol";

describe("protocol boundary parser", () => {
	it("serializes client events as type/payload JSON", () => {
		const raw = serializeClientEvent({
			type: "chat.send",
			payload: { roomId: "r-1", text: "こんにちは" },
		});
		expect(JSON.parse(raw)).toEqual({
			type: "chat.send",
			payload: { roomId: "r-1", text: "こんにちは" },
		});
	});

	it("parses valid server events including match, chat, call, and signaling", () => {
		expect(
			parseServerEvent(
				JSON.stringify({
					type: "match.found",
					payload: { roomId: "room-1", peerNickname: "アリス", isCaller: true },
				}),
			),
		).toEqual({
			type: "match.found",
			payload: { roomId: "room-1", peerNickname: "アリス", isCaller: true },
		});

		expect(
			parseServerEvent(
				JSON.stringify({
					type: "call.ready",
					payload: {
						roomId: "room-1",
						iceServers: [
							{
								urls: ["turns:turn.example.com:5349?transport=tcp"],
								username: "u",
								credential: "c",
							},
						],
						ttlSeconds: 300,
						isCaller: false,
					},
				}),
			),
		).toEqual({
			type: "call.ready",
			payload: {
				roomId: "room-1",
				iceServers: [
					{
						urls: ["turns:turn.example.com:5349?transport=tcp"],
						username: "u",
						credential: "c",
					},
				],
				ttlSeconds: 300,
				isCaller: false,
			},
		});

		expect(
			parseServerEvent(
				JSON.stringify({
					type: "webrtc.ice",
					payload: {
						roomId: "room-1",
						candidate:
							"candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 0.0.0.0 rport 0",
						sdpMid: "0",
						sdpMLineIndex: 0,
					},
				}),
			),
		).toEqual({
			type: "webrtc.ice",
			payload: {
				roomId: "room-1",
				candidate:
					"candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 0.0.0.0 rport 0",
				sdpMid: "0",
				sdpMLineIndex: 0,
			},
		});
	});

	it("rejects malformed JSON, unknown events, and incomplete payloads", () => {
		expect(parseServerEvent("{broken")).toBeNull();
		expect(parseServerEvent("[]")).toBeNull();
		expect(
			parseServerEvent(JSON.stringify({ type: "unknown.evt" })),
		).toBeNull();
		expect(
			parseServerEvent(
				JSON.stringify({
					type: "match.found",
					payload: { roomId: "room-1" },
				}),
			),
		).toBeNull();
		expect(
			parseServerEvent(
				JSON.stringify({
					type: "call.ready",
					payload: { roomId: "room-1", iceServers: "bad", isCaller: true },
				}),
			),
		).toBeNull();
	});

	it("counts Unicode code points for surrogate-pair emoji consistently with server rune limits", () => {
		const emoji24 = "😀".repeat(MAX_NICKNAME_LENGTH);
		expect(emoji24.length).toBe(MAX_NICKNAME_LENGTH * 2);
		expect(countCodePoints(emoji24)).toBe(MAX_NICKNAME_LENGTH);
		expect(isWithinCodePointLimit(emoji24, MAX_NICKNAME_LENGTH)).toBe(true);
		expect(isWithinCodePointLimit(`${emoji24}😀`, MAX_NICKNAME_LENGTH)).toBe(
			false,
		);

		const emoji300 = "😀".repeat(MAX_REPORT_REASON_LENGTH);
		expect(isWithinCodePointLimit(emoji300, MAX_REPORT_REASON_LENGTH)).toBe(
			true,
		);
		expect(
			isWithinCodePointLimit(`${emoji300}😀`, MAX_REPORT_REASON_LENGTH),
		).toBe(false);

		const emoji500 = "😀".repeat(MAX_CHAT_MESSAGE_LENGTH);
		expect(isWithinCodePointLimit(emoji500, MAX_CHAT_MESSAGE_LENGTH)).toBe(
			true,
		);
		expect(
			isWithinCodePointLimit(`${emoji500}😀`, MAX_CHAT_MESSAGE_LENGTH),
		).toBe(false);
	});

	it("serializes optional turnstileToken on match.join and parses call.ready with empty or omitted iceServers", () => {
		expect(
			JSON.parse(
				serializeClientEvent({
					type: "match.join",
					payload: { nickname: "アリス" },
				}),
			),
		).toEqual({
			type: "match.join",
			payload: { nickname: "アリス" },
		});

		expect(
			JSON.parse(
				serializeClientEvent({
					type: "match.join",
					payload: { nickname: "アリス", turnstileToken: "ts-token-1" },
				}),
			),
		).toEqual({
			type: "match.join",
			payload: { nickname: "アリス", turnstileToken: "ts-token-1" },
		});

		for (const payload of [
			{ roomId: "room-prod", isCaller: true },
			{ roomId: "room-prod", iceServers: [], isCaller: true },
			{ roomId: "room-prod", iceServers: null, isCaller: true },
		]) {
			expect(
				parseServerEvent(JSON.stringify({ type: "call.ready", payload })),
			).toEqual({
				type: "call.ready",
				payload: {
					roomId: "room-prod",
					iceServers: [],
					ttlSeconds: 300,
					isCaller: true,
				},
			});
		}
	});
});
