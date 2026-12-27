import { describe, expect, it } from "vitest";
import { parseServerEvent, serializeClientEvent } from "./protocol";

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
});
