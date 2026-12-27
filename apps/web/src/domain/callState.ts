export type CallState =
	"idle" | "offering" | "ringing" | "connecting" | "active" | "ended";

export type CallEvent =
	"start_offer" | "receive_offer" | "accept" | "connect" | "end" | "reject";

export type TransitionResult =
	{ ok: true; state: CallState } | { ok: false; reason: "invalid_transition" };

const MAX_FOUNDATION_LEN = 32;
const MAX_COMPONENT_ID = 256;
const MAX_PRIORITY = 2147483647;

const TRANSITIONS: Record<CallState, Partial<Record<CallEvent, CallState>>> = {
	idle: {
		start_offer: "offering",
		receive_offer: "ringing",
	},
	offering: {
		accept: "connecting",
		reject: "ended",
		end: "ended",
	},
	ringing: {
		accept: "connecting",
		reject: "ended",
		end: "ended",
	},
	connecting: {
		connect: "active",
		end: "ended",
	},
	active: {
		end: "ended",
	},
	ended: {},
};

export function transitionCallState(
	current: CallState,
	event: CallEvent,
): TransitionResult {
	if (!Object.hasOwn(TRANSITIONS, current)) {
		return { ok: false, reason: "invalid_transition" };
	}
	const nextStates = TRANSITIONS[current];
	if (!Object.hasOwn(nextStates, event)) {
		return { ok: false, reason: "invalid_transition" };
	}
	const next = nextStates[event];
	if (!next) {
		return { ok: false, reason: "invalid_transition" };
	}
	return { ok: true, state: next };
}

function isPublicIpv4(raw: string): boolean {
	const parts = raw.split(".");
	if (parts.length !== 4) {
		return false;
	}
	const octets: number[] = [];
	for (const part of parts) {
		if (!/^(?:0|[1-9]\d{0,2})$/.test(part)) {
			return false;
		}
		const n = Number(part);
		if (n < 0 || n > 255) {
			return false;
		}
		octets.push(n);
	}
	const a = octets[0] ?? 0;
	const b = octets[1] ?? 0;
	if (a === 0 || a === 10 || a === 127) {
		return false;
	}
	if (a === 100 && b >= 64 && b <= 127) {
		return false;
	}
	if (a === 169 && b === 254) {
		return false;
	}
	if (a === 172 && b >= 16 && b <= 31) {
		return false;
	}
	if (a === 192 && b === 168) {
		return false;
	}
	if (a >= 224) {
		return false;
	}
	return true;
}

function parseIpv6Groups(raw: string): number[] | null {
	if (!raw.includes(":") || raw.includes("%") || raw.includes(".")) {
		return null;
	}
	const doubleSplit = raw.split("::");
	if (doubleSplit.length > 2) {
		return null;
	}
	const parsePart = (part: string): number[] | null => {
		if (part === "") {
			return [];
		}
		const items = part.split(":");
		const groups: number[] = [];
		for (const item of items) {
			if (!/^[0-9a-fA-F]{1,4}$/.test(item)) {
				return null;
			}
			groups.push(Number.parseInt(item, 16));
		}
		return groups;
	};

	const left = parsePart(doubleSplit[0] ?? "");
	if (!left) {
		return null;
	}
	if (doubleSplit.length === 1) {
		return left.length === 8 ? left : null;
	}
	const right = parsePart(doubleSplit[1] ?? "");
	if (!right) {
		return null;
	}
	const missing = 8 - (left.length + right.length);
	if (missing < 1) {
		return null;
	}
	return [...left, ...new Array<number>(missing).fill(0), ...right];
}

function isPublicIpv6(raw: string): boolean {
	const groups = parseIpv6Groups(raw);
	if (groups?.length !== 8) {
		return false;
	}
	const allZero = groups.every((g) => g === 0);
	if (allZero) {
		return false;
	}
	const isLoopback =
		groups.slice(0, 7).every((g) => g === 0) && groups[7] === 1;
	if (isLoopback) {
		return false;
	}
	const isIpv4Mapped =
		groups.slice(0, 5).every((g) => g === 0) && groups[5] === 0xffff;
	if (isIpv4Mapped) {
		return false;
	}
	const first = groups[0] ?? 0;
	if ((first & 0xff00) === 0xff00) {
		return false;
	}
	if ((first & 0xffc0) === 0xfe80) {
		return false;
	}
	if ((first & 0xfe00) === 0xfc00) {
		return false;
	}
	return true;
}

function isPublicIpLiteral(raw: string): boolean {
	return isPublicIpv4(raw) || isPublicIpv6(raw);
}

// RFC 8839 syntax + public IP + zeroed raddr/rport check to prevent IP leaks.
export function isRelayIceCandidate(raw: string): boolean {
	if (
		raw === "" ||
		!/^[\x20-\x7e]+$/.test(raw) ||
		raw.startsWith(" ") ||
		raw.endsWith(" ") ||
		raw.includes("  ")
	) {
		return false;
	}

	const fields = raw.split(" ");
	if (fields.length < 8) {
		return false;
	}

	const foundationField = fields[0];
	const component = fields[1];
	const transport = fields[2];
	const priority = fields[3];
	const address = fields[4];
	const port = fields[5];
	const typKeyword = fields[6];
	const typValue = fields[7];

	if (!foundationField?.startsWith("candidate:")) {
		return false;
	}
	const foundation = foundationField.slice("candidate:".length);
	if (
		foundation.length === 0 ||
		foundation.length > MAX_FOUNDATION_LEN ||
		!/^[A-Za-z0-9+/]+$/.test(foundation)
	) {
		return false;
	}
	if (
		!component ||
		!/^[1-9]\d*$/.test(component) ||
		Number(component) > MAX_COMPONENT_ID
	) {
		return false;
	}
	const lowerTransport = transport?.toLowerCase();
	if (lowerTransport !== "udp" && lowerTransport !== "tcp") {
		return false;
	}
	if (
		!priority ||
		!/^[1-9]\d*$/.test(priority) ||
		Number(priority) > MAX_PRIORITY
	) {
		return false;
	}
	if (!address || !isPublicIpLiteral(address)) {
		return false;
	}
	if (!port || !/^[1-9]\d*$/.test(port)) {
		return false;
	}
	const portNum = Number(port);
	if (portNum < 1 || portNum > 65535) {
		return false;
	}
	if (typKeyword !== "typ" || typValue !== "relay") {
		return false;
	}

	const extra = fields.slice(8);
	if (extra.length % 2 !== 0) {
		return false;
	}
	const seenKeys = new Set<string>();
	for (let i = 0; i < extra.length; i += 2) {
		const key = extra[i]?.toLowerCase() ?? "";
		const val = extra[i + 1] ?? "";
		if (key === "" || key === "typ" || seenKeys.has(key)) {
			return false;
		}
		seenKeys.add(key);

		if (key === "raddr" && val !== "0.0.0.0" && val !== "::") {
			return false;
		}
		if (key === "rport" && val !== "0") {
			return false;
		}
	}
	return true;
}
