export const DEFAULT_NICKNAME = "名無しのパット";
export const MAX_NICKNAME_LENGTH = 24;
export const MAX_CHAT_MESSAGE_LENGTH = 500;
export const MAX_REPORT_REASON_LENGTH = 300;

export function countCodePoints(value: string): number {
	return Array.from(value).length;
}

export function isWithinCodePointLimit(value: string, max: number): boolean {
	return countCodePoints(value.trim()) <= max;
}

export interface IceServerConfig {
	urls: string | string[];
	username?: string;
	credential?: string;
}

export interface RelayIceCandidateData {
	candidate: string;
	sdpMid: string | null;
	sdpMLineIndex: number | null;
}

export interface ChatMessageItem {
	messageId: string;
	senderNickname: string;
	text: string;
	sentAt: string;
	fromSelf: boolean;
}

export type ClientEvent =
	| {
			type: "match.join";
			payload: { nickname: string; turnstileToken?: string };
	  }
	| { type: "match.cancel"; payload: Record<string, never> }
	| { type: "chat.send"; payload: { roomId: string; text: string } }
	| { type: "call.request"; payload: { roomId: string } }
	| { type: "call.accept"; payload: { roomId: string } }
	| { type: "call.reject"; payload: { roomId: string } }
	| { type: "call.end"; payload: { roomId: string } }
	| { type: "webrtc.offer"; payload: { roomId: string; sdp: string } }
	| { type: "webrtc.answer"; payload: { roomId: string; sdp: string } }
	| {
			type: "webrtc.ice";
			payload: {
				roomId: string;
				candidate: string;
				sdpMid: string | null;
				sdpMLineIndex: number | null;
			};
	  }
	| { type: "room.leave"; payload: { roomId: string } }
	| { type: "user.block"; payload: { roomId: string } }
	| { type: "user.report"; payload: { roomId: string; reason: string } };

export type ServerEvent =
	| { type: "session.ready"; payload: { userId: string } }
	| { type: "match.queued"; payload: { nickname: string } }
	| { type: "match.cancelled" }
	| {
			type: "match.found";
			payload: { roomId: string; peerNickname: string; isCaller: boolean };
	  }
	| {
			type: "chat.message";
			payload: ChatMessageItem & { roomId: string };
	  }
	| { type: "call.ringing"; payload: { roomId: string } }
	| {
			type: "call.incoming";
			payload: { roomId: string; fromNickname: string };
	  }
	| {
			type: "call.ready";
			payload: {
				roomId: string;
				iceServers: IceServerConfig[];
				ttlSeconds: number;
				isCaller: boolean;
			};
	  }
	| { type: "call.ended"; payload: { roomId: string; reason: string } }
	| { type: "webrtc.offer"; payload: { roomId: string; sdp: string } }
	| { type: "webrtc.answer"; payload: { roomId: string; sdp: string } }
	| {
			type: "webrtc.ice";
			payload: RelayIceCandidateData & { roomId: string };
	  }
	| { type: "room.left"; payload: { roomId: string } }
	| { type: "peer.left"; payload: { roomId: string; reason: string } }
	| { type: "user.blocked"; payload: { roomId: string } }
	| { type: "user.reported"; payload: { roomId: string } }
	| { type: "error"; payload: { code: string; message: string } };

export function serializeClientEvent(event: ClientEvent): string {
	return JSON.stringify(event);
}

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

function asString(value: unknown): string | null {
	return typeof value === "string" ? value : null;
}

function asBoolean(value: unknown): boolean | null {
	return typeof value === "boolean" ? value : null;
}

function parseIceServers(raw: unknown): IceServerConfig[] | null {
	if (!Array.isArray(raw)) {
		return null;
	}
	const out: IceServerConfig[] = [];
	for (const item of raw) {
		if (!isRecord(item)) {
			return null;
		}
		const urlsRaw = item.urls;
		let urls: string | string[];
		if (typeof urlsRaw === "string") {
			urls = urlsRaw;
		} else if (
			Array.isArray(urlsRaw) &&
			urlsRaw.every((u) => typeof u === "string")
		) {
			urls = urlsRaw;
		} else {
			return null;
		}
		const entry: IceServerConfig = { urls };
		if (typeof item.username === "string") {
			entry.username = item.username;
		}
		if (typeof item.credential === "string") {
			entry.credential = item.credential;
		}
		out.push(entry);
	}
	return out;
}

export function parseServerEvent(raw: string): ServerEvent | null {
	let parsed: unknown;
	try {
		parsed = JSON.parse(raw);
	} catch {
		return null;
	}
	if (!isRecord(parsed)) {
		return null;
	}
	const type = asString(parsed.type);
	if (!type) {
		return null;
	}
	const payload = isRecord(parsed.payload) ? parsed.payload : {};

	switch (type) {
		case "session.ready": {
			const userId = asString(payload.userId);
			return userId ? { type, payload: { userId } } : null;
		}
		case "match.queued": {
			const nickname = asString(payload.nickname);
			return nickname !== null ? { type, payload: { nickname } } : null;
		}
		case "match.cancelled":
			return { type };
		case "match.found": {
			const roomId = asString(payload.roomId);
			const peerNickname = asString(payload.peerNickname);
			const isCaller = asBoolean(payload.isCaller);
			if (!roomId || peerNickname === null || isCaller === null) {
				return null;
			}
			return { type, payload: { roomId, peerNickname, isCaller } };
		}
		case "chat.message": {
			const roomId = asString(payload.roomId);
			const messageId = asString(payload.messageId);
			const senderNickname = asString(payload.senderNickname);
			const text = asString(payload.text);
			const sentAt = asString(payload.sentAt);
			const fromSelf = asBoolean(payload.fromSelf);
			if (
				!roomId ||
				!messageId ||
				senderNickname === null ||
				text === null ||
				!sentAt ||
				fromSelf === null
			) {
				return null;
			}
			return {
				type,
				payload: {
					roomId,
					messageId,
					senderNickname,
					text,
					sentAt,
					fromSelf,
				},
			};
		}
		case "call.ringing": {
			const roomId = asString(payload.roomId);
			return roomId ? { type, payload: { roomId } } : null;
		}
		case "call.incoming": {
			const roomId = asString(payload.roomId);
			const fromNickname = asString(payload.fromNickname);
			if (!roomId || fromNickname === null) {
				return null;
			}
			return { type, payload: { roomId, fromNickname } };
		}
		case "call.ready": {
			const roomId = asString(payload.roomId);
			const iceServers =
				payload.iceServers === undefined || payload.iceServers === null
					? []
					: parseIceServers(payload.iceServers);
			const isCaller = asBoolean(payload.isCaller);
			const ttlSeconds =
				typeof payload.ttlSeconds === "number" ? payload.ttlSeconds : 300;
			if (!roomId || !iceServers || isCaller === null) {
				return null;
			}
			return {
				type,
				payload: { roomId, iceServers, ttlSeconds, isCaller },
			};
		}
		case "call.ended": {
			const roomId = asString(payload.roomId);
			const reason = asString(payload.reason) ?? "ended";
			return roomId ? { type, payload: { roomId, reason } } : null;
		}
		case "webrtc.offer":
		case "webrtc.answer": {
			const roomId = asString(payload.roomId);
			const sdp = asString(payload.sdp);
			if (!roomId || !sdp) {
				return null;
			}
			return { type, payload: { roomId, sdp } };
		}
		case "webrtc.ice": {
			const roomId = asString(payload.roomId);
			const candidate = asString(payload.candidate);
			if (!roomId || !candidate) {
				return null;
			}
			const sdpMid = typeof payload.sdpMid === "string" ? payload.sdpMid : null;
			const sdpMLineIndex =
				typeof payload.sdpMLineIndex === "number"
					? payload.sdpMLineIndex
					: null;
			return {
				type,
				payload: { roomId, candidate, sdpMid, sdpMLineIndex },
			};
		}
		case "room.left":
		case "user.blocked":
		case "user.reported": {
			const roomId = asString(payload.roomId) ?? "";
			return { type, payload: { roomId } };
		}
		case "peer.left": {
			const roomId = asString(payload.roomId);
			const reason = asString(payload.reason) ?? "left";
			return roomId ? { type, payload: { roomId, reason } } : null;
		}
		case "error": {
			const code = asString(payload.code) ?? "error";
			const message = asString(payload.message) ?? "エラーが発生しました";
			return { type, payload: { code, message } };
		}
		default:
			return null;
	}
}
