/// <reference types="vite/client" />

interface ImportMetaEnv {
	readonly VITE_WS_URL?: string;
	readonly VITE_API_BASE_URL?: string;
	readonly VITE_TURN_CREDENTIALS_MODE?: string;
	readonly VITE_TURNSTILE_SITE_ID?: string;
}

interface ImportMeta {
	readonly env: ImportMetaEnv;
}
