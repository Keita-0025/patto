import { describe, expect, it } from "vitest";
import { buildWsUrl } from "./wsUrl";

describe("buildWsUrl", () => {
	it("derives ws/wss from page location and appends userId query", () => {
		expect(
			buildWsUrl({ protocol: "http:", host: "127.0.0.1:5173" }, "guest-1"),
		).toBe("ws://127.0.0.1:5173/ws?userId=guest-1");

		expect(
			buildWsUrl({ protocol: "https:", host: "patto.example" }, null),
		).toBe("wss://patto.example/ws");
	});

	it("prefers explicit override URL when provided", () => {
		expect(
			buildWsUrl(
				{ protocol: "https:", host: "patto.example" },
				"guest-2",
				"wss://ws.patto.example/v1",
			),
		).toBe("wss://ws.patto.example/v1?userId=guest-2");
	});
});
