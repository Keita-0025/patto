import { spawnSync } from "node:child_process";
import {
	copyFileSync,
	existsSync,
	mkdirSync,
	mkdtempSync,
	readdirSync,
	readFileSync,
	rmSync,
	statSync,
	writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webRoot = path.resolve(__dirname, "..");
const biomeBin = path.join(webRoot, "node_modules", ".bin", "biome");

const FORBIDDEN_VITE_ENV = /\bVITE_[A-Z0-9_]*(?:TOKEN|SECRET|KEY)[A-Z0-9_]*\b/i;
const FORBIDDEN_DIST_PATTERNS = [
	{ name: "VITE secret env", regex: FORBIDDEN_VITE_ENV },
	{ name: "AWS access key", regex: /\b(?:AKIA|ASIA)[0-9A-Z]{16}\b/ },
	{
		name: "PEM private key",
		regex: /-----BEGIN [A-Z ]*PRIVATE KEY-----/,
	},
	{
		name: "server secret env leak",
		regex: /\b(?:TURN_API_TOKEN|CLOUDFLARE_API_TOKEN|AWS_SECRET_ACCESS_KEY)\b/,
	},
	{ name: "STUN server URL", regex: /["'`]\s*stuns?:/i },
];

const FORBIDDEN_SUPPRESSIONS = [
	{ name: "biome-ignore", regex: /biome-ignore/ },
	{ name: "@ts-ignore", regex: /@ts-ignore/ },
	{ name: "@ts-expect-error", regex: /@ts-expect-error/ },
	{
		name: "test skip/only/todo",
		regex: /\b(?:it|test|describe)\.(?:skip|only|todo)\s*\(/,
	},
];

const GLOBAL_RTC_ACCESS =
	/\b(?:window|globalThis|self)\s*(?:\.\s*(?:webkit|moz)?RTCPeerConnection\b|\[\s*["'`](?:webkit|moz)?RTCPeerConnection["'`]\s*\])/;
const GLOBAL_WS_ACCESS =
	/\b(?:window|globalThis|self)\s*(?:\.\s*WebSocket\b|\[\s*["'`]WebSocket["'`]\s*\])/;

function fail(message) {
	console.error(`[verify-web-guards] FAIL: ${message}`);
	process.exit(1);
}

function collectFiles(dir, result = []) {
	for (const entry of readdirSync(dir)) {
		if (entry === "node_modules" || entry === "dist" || entry === ".git") {
			continue;
		}
		const full = path.join(dir, entry);
		const st = statSync(full);
		if (st.isDirectory()) {
			collectFiles(full, result);
		} else {
			result.push(full);
		}
	}
	return result;
}

function verifyBiomeGuards() {
	const cases = [
		{
			label: "RTCPeerConnection outside callClient.ts",
			filePath: "src/App.tsx",
			code: "export const pc = new RTCPeerConnection();\n",
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "webkitRTCPeerConnection outside callClient.ts",
			filePath: "src/App.tsx",
			code: "export const pc = new webkitRTCPeerConnection();\n",
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "mozRTCPeerConnection outside callClient.ts",
			filePath: "src/App.tsx",
			code: "export const pc = new mozRTCPeerConnection();\n",
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "WebSocket outside wsClient.ts",
			filePath: "src/App.tsx",
			code: 'export const ws = new WebSocket("wss://example.com");\n',
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "WebSocket inside callClient.ts",
			filePath: "src/lib/callClient.ts",
			code: 'export const ws = new WebSocket("wss://example.com");\n',
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "RTCPeerConnection inside wsClient.ts",
			filePath: "src/lib/wsClient.ts",
			code: "export const pc = new RTCPeerConnection();\n",
			expectRule: "noRestrictedGlobals",
		},
		{
			label: "dangerouslySetInnerHTML in JSX",
			filePath: "src/App.tsx",
			code: 'export function Bad() {\n\treturn <div dangerouslySetInnerHTML={{ __html: "x" }} />;\n}\n',
			expectRule: "noDangerouslySetInnerHtml",
		},
	];

	const tmpRoot = mkdtempSync(path.join(os.tmpdir(), "patto-web-guard-"));
	try {
		copyFileSync(
			path.join(webRoot, "biome.json"),
			path.join(tmpRoot, "biome.json"),
		);

		for (const tc of cases) {
			const target = path.join(tmpRoot, tc.filePath);
			mkdirSync(path.dirname(target), { recursive: true });
			writeFileSync(target, tc.code, "utf8");

			const res = spawnSync(biomeBin, ["lint", tc.filePath], {
				cwd: tmpRoot,
				encoding: "utf8",
			});
			const output = `${res.stdout ?? ""}\n${res.stderr ?? ""}`;
			if (res.status === 0) {
				fail(`Biome guard did NOT reject: ${tc.label}`);
			}
			if (!output.includes(tc.expectRule)) {
				fail(
					`Biome failed on "${tc.label}" without expected rule ${tc.expectRule}:\n${output}`,
				);
			}
		}
	} finally {
		rmSync(tmpRoot, { recursive: true, force: true });
	}
	console.log(
		`[verify-web-guards] OK: Biome guard rejected ${cases.length}/${cases.length} violation fixtures`,
	);
}

function verifySourceGuards() {
	for (const sample of [
		"VITE_TURN_API_TOKEN",
		"VITE_API_SECRET",
		"VITE_AWS_ACCESS_KEY",
		"VITE_SECRET_VALUE",
		"VITE_TURN_KEY_ID",
		"VITE_apiKey",
	]) {
		if (!FORBIDDEN_VITE_ENV.test(sample)) {
			fail(`self-test failed: regex did not match ${sample}`);
		}
	}
	for (const safe of ["VITE_API_URL", "VITE_APP_ENV"]) {
		if (FORBIDDEN_VITE_ENV.test(safe)) {
			fail(`self-test failed: regex falsely matched ${safe}`);
		}
	}
	for (const sample of [
		"new window.RTCPeerConnection()",
		"new globalThis.webkitRTCPeerConnection()",
		'new self["mozRTCPeerConnection"]()',
	]) {
		if (!GLOBAL_RTC_ACCESS.test(sample)) {
			fail(`self-test failed: GLOBAL_RTC_ACCESS did not match ${sample}`);
		}
	}
	for (const sample of [
		'new window.WebSocket("wss://example.com")',
		'new globalThis["WebSocket"]("wss://example.com")',
	]) {
		if (!GLOBAL_WS_ACCESS.test(sample)) {
			fail(`self-test failed: GLOBAL_WS_ACCESS did not match ${sample}`);
		}
	}

	const srcFiles = collectFiles(path.join(webRoot, "src"));
	const targets = [
		...srcFiles,
		path.join(webRoot, "index.html"),
		path.join(webRoot, "vite.config.ts"),
	];
	for (const entry of readdirSync(webRoot)) {
		if (entry.startsWith(".env")) {
			targets.push(path.join(webRoot, entry));
		}
	}

	let checked = 0;
	for (const file of targets) {
		if (!existsSync(file) || !statSync(file).isFile()) {
			continue;
		}
		checked++;
		const rel = path.relative(webRoot, file).split(path.sep).join("/");
		const content = readFileSync(file, "utf8");

		const secretMatch = content.match(FORBIDDEN_VITE_ENV);
		if (secretMatch) {
			fail(`forbidden VITE secret reference (${secretMatch[0]}) in ${rel}`);
		}

		if (rel.startsWith("src/")) {
			for (const sup of FORBIDDEN_SUPPRESSIONS) {
				if (sup.regex.test(content)) {
					fail(`forbidden check weakening (${sup.name}) in ${rel}`);
				}
			}
			if (rel !== "src/lib/callClient.ts" && GLOBAL_RTC_ACCESS.test(content)) {
				fail(`forbidden window/globalThis RTCPeerConnection access in ${rel}`);
			}
			if (rel !== "src/lib/wsClient.ts" && GLOBAL_WS_ACCESS.test(content)) {
				fail(`forbidden window/globalThis WebSocket access in ${rel}`);
			}
		}
	}
	if (checked === 0) {
		fail("source guard scan checked 0 files");
	}
	console.log(
		`[verify-web-guards] OK: Source secret/bypass/suppression scan clean (${checked} files)`,
	);
}

function parseHeadersForWildcard(raw) {
	const lines = raw.split(/\r?\n/);
	let inWildcard = false;
	const headers = new Map();

	for (const line of lines) {
		if (line.trim() === "" || line.trim().startsWith("#")) {
			continue;
		}
		if (!line.startsWith(" ") && !line.startsWith("\t")) {
			inWildcard = line.trim() === "/*";
			continue;
		}
		if (!inWildcard) {
			continue;
		}
		const colon = line.indexOf(":");
		if (colon === -1) {
			continue;
		}
		const name = line.slice(0, colon).trim().toLowerCase();
		const value = line.slice(colon + 1).trim();
		headers.set(name, value);
	}
	return headers;
}

function verifyCspHeaders(headersRaw) {
	const headers = parseHeadersForWildcard(headersRaw);
	const csp = headers.get("content-security-policy");
	if (!csp) {
		fail("dist/_headers missing Content-Security-Policy under /*");
	}

	const directives = new Map();
	for (const part of csp.split(";")) {
		const trimmed = part.trim();
		if (trimmed === "") {
			continue;
		}
		const tokens = trimmed.split(/\s+/);
		const name = tokens[0]?.toLowerCase() ?? "";
		const values = tokens.slice(1);
		if (directives.has(name)) {
			fail(`dist/_headers contains duplicate CSP directive: ${name}`);
		}
		directives.set(name, values);
	}

	const exactDirectives = {
		"default-src": ["'none'"],
		"script-src": ["'self'"],
		"style-src": ["'self'"],
		"img-src": ["'self'"],
		"font-src": ["'self'"],
		"base-uri": ["'none'"],
		"form-action": ["'none'"],
		"frame-ancestors": ["'none'"],
		"object-src": ["'none'"],
	};
	for (const [name, expected] of Object.entries(exactDirectives)) {
		const actual = directives.get(name);
		if (
			!actual ||
			actual.length !== expected.length ||
			actual.some((v, idx) => v !== expected[idx])
		) {
			fail(
				`dist/_headers CSP ${name} must be "${expected.join(" ")}", got "${actual?.join(" ") ?? "<missing>"}"`,
			);
		}
	}

	const forbiddenTokens = new Set([
		"'unsafe-inline'",
		"'unsafe-eval'",
		"*",
		"http:",
		"https:",
		"data:",
	]);
	for (const [name, values] of directives.entries()) {
		for (const token of values) {
			if (forbiddenTokens.has(token.toLowerCase())) {
				fail(`dist/_headers CSP ${name} contains forbidden token: ${token}`);
			}
		}
	}

	if (headers.get("x-content-type-options") !== "nosniff") {
		fail("dist/_headers must set X-Content-Type-Options: nosniff");
	}
	if (headers.get("referrer-policy") !== "no-referrer") {
		fail("dist/_headers must set Referrer-Policy: no-referrer");
	}
}

function verifyDistArtifacts() {
	const distDir = path.join(webRoot, "dist");
	if (!existsSync(distDir)) {
		fail("dist/ directory does not exist (run vite build first)");
	}

	const distFiles = collectFiles(distDir);
	const jsFiles = distFiles.filter((f) => f.endsWith(".js"));
	if (jsFiles.length === 0) {
		fail("dist/ contains no built .js files");
	}

	for (const file of distFiles) {
		const content = readFileSync(file, "utf8");
		for (const pattern of FORBIDDEN_DIST_PATTERNS) {
			const match = content.match(pattern.regex);
			if (match) {
				fail(
					`forbidden pattern (${pattern.name}: ${match[0]}) found in ${path.relative(webRoot, file)}`,
				);
			}
		}
	}

	const headersPath = path.join(distDir, "_headers");
	if (!existsSync(headersPath)) {
		fail("dist/_headers is missing (public/_headers must be copied to dist)");
	}
	verifyCspHeaders(readFileSync(headersPath, "utf8"));

	console.log(
		`[verify-web-guards] OK: dist/ secret & strict CSP scan clean (${distFiles.length} files, ${jsFiles.length} JS bundles)`,
	);
}

verifyBiomeGuards();
verifySourceGuards();
verifyDistArtifacts();
