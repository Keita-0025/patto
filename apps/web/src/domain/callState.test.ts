import { describe, expect, it } from "vitest";
import {
	type CallEvent,
	type CallState,
	isRelayIceCandidate,
	transitionCallState,
} from "./callState";

describe("transitionCallState", () => {
	it("transitions through a full caller lifecycle", () => {
		const r1 = transitionCallState("idle", "start_offer");
		expect(r1).toEqual({ ok: true, state: "offering" });
		if (!r1.ok) return;

		const r2 = transitionCallState(r1.state, "accept");
		expect(r2).toEqual({ ok: true, state: "connecting" });
		if (!r2.ok) return;

		const r3 = transitionCallState(r2.state, "connect");
		expect(r3).toEqual({ ok: true, state: "active" });
		if (!r3.ok) return;

		const r4 = transitionCallState(r3.state, "end");
		expect(r4).toEqual({ ok: true, state: "ended" });
	});

	it("transitions through callee reject lifecycle", () => {
		const r1 = transitionCallState("idle", "receive_offer");
		expect(r1).toEqual({ ok: true, state: "ringing" });
		if (!r1.ok) return;

		const r2 = transitionCallState(r1.state, "reject");
		expect(r2).toEqual({ ok: true, state: "ended" });
	});

	it("rejects invalid, unknown, and prototype-property transitions", () => {
		expect(transitionCallState("idle", "connect")).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
		expect(transitionCallState("ended", "start_offer")).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
		expect(transitionCallState("active", "accept")).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
		expect(transitionCallState("unknown" as CallState, "end")).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
		expect(transitionCallState("idle", "constructor" as CallEvent)).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
		expect(transitionCallState("idle", "toString" as CallEvent)).toEqual({
			ok: false,
			reason: "invalid_transition",
		});
	});
});

describe("isRelayIceCandidate", () => {
	it("accepts valid IPv4/IPv6 relay candidates up to RFC 8839 limits", () => {
		expect(
			isRelayIceCandidate(
				"candidate:842163049 1 udp 1677729535 203.0.113.10 54321 typ relay raddr 0.0.0.0 rport 0 generation 0",
			),
		).toBe(true);
		expect(
			isRelayIceCandidate(
				`candidate:${"a".repeat(32)} 256 udp 2147483647 100.63.255.255 65535 typ relay`,
			),
		).toBe(true);
		expect(
			isRelayIceCandidate("candidate:1 1 udp 1000 100.128.0.1 443 typ relay"),
		).toBe(true);
		expect(
			isRelayIceCandidate(
				"candidate:1 1 tcp 1000 2001:db8::1 443 typ relay raddr :: rport 0",
			),
		).toBe(true);
	});

	it("rejects non-relay, RFC 8839 overflow, CGNAT, IPv4-mapped IPv6, private IPs, FQDNs, and malformed candidates", () => {
		const rejected = [
			"",
			"   ",
			`candidate:${"a".repeat(33)} 1 udp 1000 203.0.113.10 443 typ relay`,
			"candidate:1 257 udp 1000 203.0.113.10 443 typ relay",
			"candidate:1 1 udp 2147483648 203.0.113.10 443 typ relay",
			"candidate:1 1 udp 2122260223 203.0.113.10 54321 typ host generation 0",
			"candidate:1 1 udp 1686052607 198.51.100.42 54321 typ srflx raddr 0.0.0.0 rport 0",
			"candidate:1 1 udp 1853824767 198.51.100.99 54321 typ prflx raddr 0.0.0.0 rport 0",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 198.51.100.42 rport 0",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 0.0.0.0 rport 54321",
			"candidate:1 1 udp 1000 100.64.0.0 443 typ relay",
			"candidate:1 1 udp 1000 100.127.255.255 443 typ relay",
			"candidate:1 1 udp 1000 0.1.2.3 443 typ relay",
			"candidate:1 1 udp 1000 240.1.2.3 443 typ relay",
			"candidate:1 1 udp 1000 192.168.1.10 443 typ relay",
			"candidate:1 1 udp 1000 127.0.0.1 443 typ relay",
			"candidate:1 1 udp 1000 ::ffff:c0a8:101 443 typ relay",
			"candidate:1 1 udp 1000 ::ffff:7f00:1 443 typ relay",
			"candidate:1 1 udp 1000 fe80::1 443 typ relay",
			"candidate:1 1 udp 1000 fc00::1 443 typ relay",
			"candidate:1 1 udp 1000 leak.example.com 443 typ relay",
			"candidate:1 1 udp 1000 abc.local 443 typ relay",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ RELAY",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay\ncandidate:2 1 udp 2000 203.0.113.11 5555 typ host",
			"candidate:1 1 udp 1000 203.0.113.10  443 typ relay",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay typ host",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay generation",
			"candidate:1 1 udp 1000 203.0.113.10 443 typ relay raddr 0.0.0.0 raddr 0.0.0.0",
			"candidate:1 1 udp 1000 203.0.113.10 0 typ relay",
			"candidate:1 1 udp 1000 203.0.113.10 70000 typ relay",
			"842163049 1 udp 1000 203.0.113.10 443 typ relay",
		];
		for (const candidate of rejected) {
			expect(isRelayIceCandidate(candidate)).toBe(false);
		}
	});
});
