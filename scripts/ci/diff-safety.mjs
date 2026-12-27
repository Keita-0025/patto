const PROTECTED_PREFIXES = [".github/", "scripts/ci/", "apps/web/scripts/"];

const PROTECTED_EXACT_PATHS = new Set(["apps/web/index.html"]);

const PROTECTED_BASENAMES = new Set([
	"AGENTS.md",
	".coderabbit.yaml",
	".coderabbit.yml",
	".gitleaks.toml",
	".gitleaksignore",
	".npmrc",
	"Makefile",
	"biome.json",
	"biome.jsonc",
	".golangci.yml",
	".golangci.yaml",
	"arch_test.go",
	"verify-web-guards.mjs",
	"go.mod",
	"go.sum",
	"package.json",
	"pnpm-lock.yaml",
	"pnpm-workspace.yaml",
]);

const PROTECTED_CONFIG_NAME_RES = [
	/^tsconfig(?:[.-].*)?\.json$/,
	/^(?:vite|vitest)\.config\.[cm]?[jt]s$/,
];

const HIGH_RISK_PREFIXES = [
	"apps/api/internal/adapter/turn/",
	"apps/api/internal/call/",
	"apps/api/internal/safety/",
	"infra/",
	"terraform/",
];

const HIGH_RISK_EXACT_PATHS = new Set([
	"apps/web/src/lib/callClient.ts",
	"apps/web/src/domain/callState.ts",
]);

const HIGH_RISK_EXT_RE = /\.(?:tf|tfvars|hcl)$/i;

const GO_TEST_DEF_PATTERNS = [
	/^\s*func\s+Test[A-Za-z0-9_]*\s*\(/,
	/^\s*[A-Za-z_][A-Za-z0-9_]*\.Run\s*\(/,
];

const JS_TEST_DEF_PATTERNS = [
	/^\s*(?:it|test|describe)\s*(?:\.\s*(?:each|for|concurrent|sequential))*\s*\(/,
];

const GO_SKIP_PATTERNS = [
	{ name: "t.Skip", regex: /\.Skip(?:f|Now)?\s*\(/ },
];

const GO_TEST_BUILD_TAG_PATTERNS = [
	{
		name: "go:build tag in test",
		regex: /^\s*\/\/\s*(?:go:build|\+build)\b/,
	},
];

const JS_SKIP_PATTERNS = [
	{
		name: "test skip/only/todo/fixme",
		regex:
			/\b(?:it|test|describe)\s*(?:\.\s*[A-Za-z_$][A-Za-z0-9_$]*)*\s*\.\s*(?:skip|only|todo|fixme|skipIf|runIf)\b/,
	},
	{
		name: "bracket test skip/only/todo/fixme",
		regex:
			/\b(?:it|test|describe)\s*\[\s*["'`](?:skip|only|todo|fixme|skipIf|runIf)["'`]\s*\]/,
	},
	{
		name: "x/f test modifier",
		regex: /\b(?:xit|xtest|xdescribe|fit|ftest|fdescribe)\s*\(/,
	},
];

const JS_TEST_FILE_EXTRA_SKIP_PATTERNS = [
	{
		name: "chained .skip/.only/.todo/.fixme",
		regex: /\.\s*(?:skip|only|todo|fixme|skipIf|runIf)\s*\(/,
	},
	{
		name: "test option skip/only/todo",
		regex: /[{,]\s*(?:skip|only|todo)\s*:/,
	},
];

const SUPPRESSION_PATTERNS = [
	{ name: "//nolint", regex: /(?:\/\/|\/\*)\s*nolint\b/i },
	{ name: "//lint:ignore", regex: /\/\/\s*lint:ignore\b/i },
	{ name: "biome-ignore", regex: /biome-ignore\b/i },
	{ name: "@ts-ignore", regex: /@ts-ignore\b/i },
	{ name: "@ts-expect-error", regex: /@ts-expect-error\b/i },
	{ name: "@ts-nocheck", regex: /@ts-nocheck\b/i },
	{ name: "#nosec", regex: /#nosec\b/i },
];

const JS_TS_EXT_RE = /\.[cm]?[jt]sx?$/i;
const CODE_OR_CONFIG_EXT_RE =
	/\.(?:go|[cm]?[jt]sx?|css|html?|sh|bash|zsh|ya?ml|jsonc?|toml|sql|tf|tfvars|hcl)$/i;
const DOC_ONLY_EXT_RE = /\.(?:md|markdown|txt)$/i;

export function normalizeRepoPath(rawPath) {
	if (typeof rawPath !== "string") {
		return null;
	}
	const cleaned = rawPath
		.replace(/\\/g, "/")
		.replace(/^\.\//, "")
		.replace(/^\/+/, "")
		.trim();
	if (cleaned === "") {
		return null;
	}
	const segments = cleaned.split("/");
	if (segments.some((seg) => seg === "" || seg === "." || seg === "..")) {
		return null;
	}
	return segments.join("/");
}

function getBasename(repoPath) {
	const idx = repoPath.lastIndexOf("/");
	return idx === -1 ? repoPath : repoPath.slice(idx + 1);
}

export function isProtectedPath(repoPath) {
	if (PROTECTED_EXACT_PATHS.has(repoPath)) {
		return true;
	}
	for (const prefix of PROTECTED_PREFIXES) {
		if (repoPath.startsWith(prefix)) {
			return true;
		}
	}
	if (repoPath === "public/_headers" || repoPath.endsWith("/public/_headers")) {
		return true;
	}
	const base = getBasename(repoPath);
	if (PROTECTED_BASENAMES.has(base)) {
		return true;
	}
	if (PROTECTED_CONFIG_NAME_RES.some((re) => re.test(base))) {
		return true;
	}
	return false;
}

export function isHighRiskPath(repoPath) {
	if (HIGH_RISK_EXACT_PATHS.has(repoPath)) {
		return true;
	}
	if (HIGH_RISK_EXT_RE.test(repoPath)) {
		return true;
	}
	for (const prefix of HIGH_RISK_PREFIXES) {
		if (repoPath.startsWith(prefix)) {
			return true;
		}
	}
	return false;
}

export function isTestFile(repoPath) {
	if (repoPath.endsWith("_test.go")) {
		return true;
	}
	if (/\.(?:test|spec)\.[cm]?[jt]sx?$/i.test(repoPath)) {
		return true;
	}
	if (/(?:^|\/)__tests__\/.+\.[cm]?[jt]sx?$/i.test(repoPath)) {
		return true;
	}
	return false;
}

export function parsePatchLines(patch) {
	const added = [];
	const removed = [];
	if (typeof patch !== "string" || patch === "") {
		return { added, removed };
	}
	for (const line of patch.split(/\r?\n/)) {
		// Unified diff headers start with "+++ b/" / "+++ /dev/null" or "--- a/" / "--- /dev/null";
		// lines starting with "+++x" can be real added code such as "+ ++i;".
		if (
			line.startsWith("+++ b/") ||
			line === "+++ /dev/null" ||
			line.startsWith("--- a/") ||
			line === "--- /dev/null"
		) {
			continue;
		}
		if (line.startsWith("+")) {
			added.push(line.slice(1));
		} else if (line.startsWith("-")) {
			removed.push(line.slice(1));
		}
	}
	return { added, removed };
}

function countMatchingLines(lines, patterns) {
	let count = 0;
	for (const line of lines) {
		if (patterns.some((re) => re.test(line))) {
			count++;
		}
	}
	return count;
}

function shouldInspectPatch(repoPath, testFile) {
	if (testFile) {
		return true;
	}
	if (DOC_ONLY_EXT_RE.test(repoPath)) {
		return false;
	}
	return CODE_OR_CONFIG_EXT_RE.test(repoPath);
}

export function inspectDiffSafety({ files, expectedChangedFiles } = {}) {
	const reasons = [];

	if (!Array.isArray(files) || files.length === 0) {
		reasons.push({
			code: "incomplete_file_list",
			file: "",
			detail: "PR変更ファイル一覧が空または未取得のため安全性を検証できません",
		});
		return { safe: false, reasons };
	}

	if (
		typeof expectedChangedFiles === "number" &&
		expectedChangedFiles > files.length
	) {
		reasons.push({
			code: "incomplete_file_list",
			file: "",
			detail: `変更ファイル数 ${expectedChangedFiles} 件に対して ${files.length} 件しか取得できていません`,
		});
	}

	for (const entry of files) {
		const filename = normalizeRepoPath(entry?.filename);
		if (!filename) {
			reasons.push({
				code: "invalid_path",
				file: String(entry?.filename ?? ""),
				detail: "不正なファイルパスが含まれています",
			});
			continue;
		}

		const prevFilename =
			entry?.previous_filename !== undefined &&
			entry?.previous_filename !== null
				? normalizeRepoPath(entry.previous_filename)
				: null;
		if (
			entry?.previous_filename !== undefined &&
			entry?.previous_filename !== null &&
			!prevFilename
		) {
			reasons.push({
				code: "invalid_path",
				file: String(entry.previous_filename),
				detail: "不正なリネーム元ファイルパスが含まれています",
			});
		}

		const pathsToCheck = prevFilename ? [filename, prevFilename] : [filename];

		if (pathsToCheck.some((p) => isProtectedPath(p))) {
			reasons.push({
				code: "protected_file",
				file: filename,
				detail: "保護対象ファイル（設定・CI・ガードレール・依存定義）の変更です",
			});
		}

		if (pathsToCheck.some((p) => isHighRiskPath(p))) {
			reasons.push({
				code: "high_risk_path",
				file: filename,
				detail: "patto 危険領域（TURN・通話・安全機能・callClient・インフラ）の変更です",
			});
		}

		const currentIsTest = isTestFile(filename);
		const prevIsTest = prevFilename ? isTestFile(prevFilename) : false;

		if (entry?.status === "removed" && currentIsTest) {
			reasons.push({
				code: "test_file_removed",
				file: filename,
				detail: "テストファイルが削除されています",
			});
			continue;
		}

		if (prevIsTest && !currentIsTest) {
			reasons.push({
				code: "test_file_removed",
				file: filename,
				detail: `テストファイル ${prevFilename} が非テストファイルへリネームされています`,
			});
		}

		if (entry?.status === "removed") {
			continue;
		}

		if (!shouldInspectPatch(filename, currentIsTest)) {
			continue;
		}

		const hasChanges =
			typeof entry?.changes === "number" ? entry.changes > 0 : true;
		if (typeof entry?.patch !== "string" || entry.patch.trim() === "") {
			if (hasChanges) {
				reasons.push({
					code: "missing_patch",
					file: filename,
					detail: "diff パッチが省略または空のためテスト削除・抑止追加を検証できません",
				});
			}
			continue;
		}

		const { added, removed } = parsePatchLines(entry.patch);

		if (currentIsTest) {
			const defPatterns = filename.endsWith(".go")
				? GO_TEST_DEF_PATTERNS
				: JS_TEST_DEF_PATTERNS;
			const removedTests = countMatchingLines(removed, defPatterns);
			const addedTests = countMatchingLines(added, defPatterns);
			if (removedTests > addedTests) {
				reasons.push({
					code: "test_case_removed",
					file: filename,
					detail: `テスト定義が減少しています（削除 ${removedTests} 件 / 追加 ${addedTests} 件）`,
				});
			}
		}

		const skipPatterns = filename.endsWith(".go")
			? currentIsTest
				? [...GO_SKIP_PATTERNS, ...GO_TEST_BUILD_TAG_PATTERNS]
				: GO_SKIP_PATTERNS
			: JS_TS_EXT_RE.test(filename)
				? currentIsTest
					? [...JS_SKIP_PATTERNS, ...JS_TEST_FILE_EXTRA_SKIP_PATTERNS]
					: JS_SKIP_PATTERNS
				: [];

		const matchedSkipNames = new Set();
		for (const line of added) {
			for (const pat of skipPatterns) {
				if (pat.regex.test(line)) {
					matchedSkipNames.add(pat.name);
				}
			}
		}
		for (const name of matchedSkipNames) {
			reasons.push({
				code: "test_skip_added",
				file: filename,
				detail: `テスト無効化・スキップ（${name}）が追加されています`,
			});
		}

		const matchedSuppressions = new Set();
		for (const line of added) {
			for (const pat of SUPPRESSION_PATTERNS) {
				if (pat.regex.test(line)) {
					matchedSuppressions.add(pat.name);
				}
			}
		}
		for (const name of matchedSuppressions) {
			reasons.push({
				code: "suppression_added",
				file: filename,
				detail: `検査抑止ディレクティブ（${name}）が追加されています`,
			});
		}
	}

	return {
		safe: reasons.length === 0,
		reasons,
	};
}
