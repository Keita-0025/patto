const GUEST_ID_STORAGE_KEY = "patto_guest_user_id";

export function loadGuestUserId(): string | null {
	try {
		const raw = window.sessionStorage.getItem(GUEST_ID_STORAGE_KEY);
		return raw && raw.trim() !== "" ? raw.trim() : null;
	} catch {
		return null;
	}
}

export function saveGuestUserId(userId: string): void {
	try {
		window.sessionStorage.setItem(GUEST_ID_STORAGE_KEY, userId);
	} catch {
		return;
	}
}

export function buildWsUrl(
	location: Pick<Location, "protocol" | "host">,
	userId: string | null,
	overrideUrl?: string,
): string {
	const base =
		overrideUrl && overrideUrl.trim() !== ""
			? overrideUrl.trim()
			: `${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}/ws`;
	const parsed = new URL(base);
	if (userId && userId.trim() !== "") {
		parsed.searchParams.set("userId", userId.trim());
	}
	return parsed.toString();
}
