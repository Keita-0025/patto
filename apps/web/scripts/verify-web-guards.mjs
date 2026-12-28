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
import { parseSync } from "vite";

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
];

const GLOBAL_HOST_NAMES = new Set(["window", "globalThis", "self"]);
const RTC_GLOBAL_NAMES = new Set([
	"RTCPeerConnection",
	"webkitRTCPeerConnection",
	"mozRTCPeerConnection",
]);
const WS_GLOBAL_NAMES = new Set(["WebSocket"]);
const TEST_RUNNER_NAMES = new Set(["it", "test", "describe"]);
const FORBIDDEN_TEST_MODIFIERS = new Set(["skip", "only", "todo", "fixme"]);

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

function estreePropertyName(node, computed) {
	if (!node) {
		return null;
	}
	if (!computed && node.type === "Identifier") {
		return node.name;
	}
	if (node.type === "Literal" && typeof node.value === "string") {
		return node.value;
	}
	if (
		node.type === "TemplateLiteral" &&
		node.expressions.length === 0 &&
		node.quasis.length === 1
	) {
		return node.quasis[0].value.cooked;
	}
	return null;
}

function unwrapChain(expr) {
	let curr = expr;
	const props = [];
	while (curr) {
		if (curr.type === "ChainExpression") {
			curr = curr.expression;
			continue;
		}
		if (curr.type === "MemberExpression") {
			const prop = estreePropertyName(curr.property, curr.computed);
			if (prop) {
				props.push(prop);
			}
			curr = curr.object;
			continue;
		}
		break;
	}
	const root = curr?.type === "Identifier" ? curr.name : null;
	return { root, props };
}

function walkEstree(node, visitor) {
	if (!node || typeof node !== "object") {
		return;
	}
	if (Array.isArray(node)) {
		for (const item of node) {
			walkEstree(item, visitor);
		}
		return;
	}
	if (typeof node.type === "string") {
		visitor(node);
	}
	for (const key of Object.keys(node)) {
		if (key === "start" || key === "end" || key === "loc") {
			continue;
		}
		walkEstree(node[key], visitor);
	}
}

function inspectSourceAst(relPath, content) {
	const violations = [];
	const parsed = parseSync(relPath, content);
	if (parsed.errors && parsed.errors.length > 0) {
		violations.push(`parse error in ${relPath}: ${parsed.errors[0].message}`);
		return violations;
	}

	const allowRtc = relPath === "src/lib/callClient.ts";
	const allowWs = relPath === "src/lib/wsClient.ts";

	function checkGlobalMember(propName, via) {
		if (!propName) {
			return;
		}
		if (RTC_GLOBAL_NAMES.has(propName) && !allowRtc) {
			violations.push(
				`forbidden ${via} RTCPeerConnection access in ${relPath}`,
			);
		}
		if (WS_GLOBAL_NAMES.has(propName) && !allowWs) {
			violations.push(`forbidden ${via} WebSocket access in ${relPath}`);
		}
	}

	function checkDestructuredPattern(pattern, hostName) {
		if (pattern?.type !== "ObjectPattern") {
			return;
		}
		for (const prop of pattern.properties) {
			if (prop.type === "Property") {
				const name = estreePropertyName(prop.key, prop.computed);
				checkGlobalMember(name, `destructured ${hostName}`);
			}
		}
	}

	walkEstree(parsed.program, (node) => {
		if (
			node.type === "MemberExpression" &&
			node.object?.type === "Identifier" &&
			GLOBAL_HOST_NAMES.has(node.object.name)
		) {
			const prop = estreePropertyName(node.property, node.computed);
			checkGlobalMember(prop, node.object.name);
		} else if (
			node.type === "VariableDeclarator" &&
			node.init?.type === "Identifier" &&
			GLOBAL_HOST_NAMES.has(node.init.name)
		) {
			checkDestructuredPattern(node.id, node.init.name);
		} else if (
			node.type === "AssignmentExpression" &&
			node.operator === "=" &&
			node.right?.type === "Identifier" &&
			GLOBAL_HOST_NAMES.has(node.right.name)
		) {
			checkDestructuredPattern(node.left, node.right.name);
		} else if (node.type === "CallExpression") {
			const { root, props } = unwrapChain(node.callee);
			if (root && TEST_RUNNER_NAMES.has(root)) {
				for (const p of props) {
					if (FORBIDDEN_TEST_MODIFIERS.has(p)) {
						violations.push(`forbidden test modifier (.${p}) in ${relPath}`);
					}
				}
			}
		}
	});

	return violations;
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
		{
			label: "bracket skipped test in Biome",
			filePath: "src/domain/sample.test.ts",
			code: 'import { test } from "vitest";\ntest["skip"]("case", () => {});\n',
			expectRule: "noSkippedTests",
		},
		{
			label: "chained focused test in Biome",
			filePath: "src/domain/sample.test.ts",
			code: 'import { test } from "vitest";\ntest.only.each([1])("case %i", () => {});\n',
			expectRule: "noFocusedTests",
		},
	];

	const tmpRoot = mkdtempSync(path.join(os.tmpdir(), "patto-web-guard-"));
	try {
		copyFileSync(
			path.join(webRoot, "biome.json"),
			path.join(tmpRoot, "biome.json"),
		);
		copyFileSync(
			path.join(webRoot, "package.json"),
			path.join(tmpRoot, "package.json"),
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

	const astSelfTests = [
		{
			label: "window.RTCPeerConnection",
			code: "export const pc = new window.RTCPeerConnection();\n",
		},
		{
			label: "globalThis bracket WebSocket",
			code: 'export const ws = new globalThis["WebSocket"]("wss://example.com");\n',
		},
		{
			label: "destructured window RTCPeerConnection",
			code: "const { RTCPeerConnection: Peer } = window;\nexport const pc = new Peer();\n",
		},
		{
			label: "destructured globalThis WebSocket",
			code: 'const { WebSocket: Socket } = globalThis;\nexport const ws = new Socket("wss://example.com");\n',
		},
		{
			label: "bracket test skip",
			code: 'test["skip"]("case", () => {});\n',
		},
		{
			label: "chained test skip.each",
			code: 'test.skip.each([1])("case %i", () => {});\n',
		},
	];
	for (const tc of astSelfTests) {
		const found = inspectSourceAst("src/App.tsx", tc.code);
		if (found.length === 0) {
			fail(`AST self-test did NOT reject: ${tc.label}`);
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
			if (rel.endsWith(".ts") || rel.endsWith(".tsx")) {
				const astViolations = inspectSourceAst(rel, content);
				if (astViolations.length > 0) {
					fail(astViolations.join("; "));
				}
			}
		}
	}
	if (checked === 0) {
		fail("source guard scan checked 0 files");
	}
	console.log(
		`[verify-web-guards] OK: Source AST/secret/suppression scan clean (${checked} files, ${astSelfTests.length}/${astSelfTests.length} AST self-tests rejected)`,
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

function validateCspHeaders(headersRaw) {
	const headers = parseHeadersForWildcard(headersRaw);
	const csp = headers.get("content-security-policy");
	if (!csp) {
		return "dist/_headers missing Content-Security-Policy under /*";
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
			return `dist/_headers contains duplicate CSP directive: ${name}`;
		}
		directives.set(name, values);
	}

	const exactDirectives = {
		"default-src": ["'none'"],
		"script-src": ["'self'", "https://challenges.cloudflare.com"],
		"frame-src": ["https://challenges.cloudflare.com"],
		"style-src": ["'self'"],
		"img-src": ["'self'"],
		"connect-src": ["'self'", "wss:"],
		"font-src": ["'self'"],
		"base-uri": ["'none'"],
		"form-action": ["'none'"],
		"frame-ancestors": ["'none'"],
		"object-src": ["'none'"],
	};
	const allowedDirectives = new Set(Object.keys(exactDirectives));

	for (const name of directives.keys()) {
		if (!allowedDirectives.has(name)) {
			return `dist/_headers contains disallowed CSP directive override: ${name}`;
		}
	}

	for (const [name, expected] of Object.entries(exactDirectives)) {
		const actual = directives.get(name);
		if (
			!actual ||
			actual.length !== expected.length ||
			actual.some((v, idx) => v !== expected[idx])
		) {
			return `dist/_headers CSP ${name} must be "${expected.join(" ")}", got "${actual?.join(" ") ?? "<missing>"}"`;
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
				return `dist/_headers CSP ${name} contains forbidden token: ${token}`;
			}
		}
	}

	if (headers.get("x-content-type-options") !== "nosniff") {
		return "dist/_headers must set X-Content-Type-Options: nosniff";
	}
	if (headers.get("referrer-policy") !== "no-referrer") {
		return "dist/_headers must set Referrer-Policy: no-referrer";
	}
	return null;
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
	const headersRaw = readFileSync(headersPath, "utf8");
	const cspErr = validateCspHeaders(headersRaw);
	if (cspErr) {
		fail(cspErr);
	}

	const weakenedCspCases = [
		{
			label: "script-src-elem override",
			raw: headersRaw.replace(
				"object-src 'none'",
				"object-src 'none'; script-src-elem https://external.example",
			),
		},
		{
			label: "extra script-src origin",
			raw: headersRaw.replace(
				"script-src 'self' https://challenges.cloudflare.com",
				"script-src 'self' https://challenges.cloudflare.com https://evil.example",
			),
		},
		{
			label: "extra frame-src origin",
			raw: headersRaw.replace(
				"frame-src https://challenges.cloudflare.com",
				"frame-src https://challenges.cloudflare.com https://evil.example",
			),
		},
		{
			label: "wildcard frame-src",
			raw: headersRaw.replace(
				"frame-src https://challenges.cloudflare.com",
				"frame-src https:",
			),
		},
		{
			label: "unsafe-inline style-src",
			raw: headersRaw.replace(
				"style-src 'self'",
				"style-src 'self' 'unsafe-inline'",
			),
		},
		{
			label: "uppercase UNSAFE-INLINE style-src",
			raw: headersRaw.replace(
				"style-src 'self'",
				"style-src 'self' 'UNSAFE-INLINE'",
			),
		},
		{
			label: "child-src override",
			raw: headersRaw.replace(
				"object-src 'none'",
				"object-src 'none'; child-src https://challenges.cloudflare.com",
			),
		},
		{
			label: "weakened connect-src with http origin",
			raw: headersRaw.replace(
				"connect-src 'self' wss:",
				"connect-src 'self' wss: http://evil.example",
			),
		},
		{
			label: "weakened connect-src with plaintext ws",
			raw: headersRaw.replace(
				"connect-src 'self' wss:",
				"connect-src 'self' ws:",
			),
		},
		{
			label: "missing connect-src directive",
			raw: headersRaw.replace("connect-src 'self' wss:; ", ""),
		},
	];
	for (const tc of weakenedCspCases) {
		if (!validateCspHeaders(tc.raw)) {
			fail(`CSP self-test failed: ${tc.label} was not rejected`);
		}
	}

	console.log(
		`[verify-web-guards] OK: dist/ secret & strict CSP scan clean (${distFiles.length} files, ${jsFiles.length} JS bundles, ${weakenedCspCases.length}/${weakenedCspCases.length} CSP self-tests rejected)`,
	);
}

verifyBiomeGuards();
verifySourceGuards();
verifyDistArtifacts();
