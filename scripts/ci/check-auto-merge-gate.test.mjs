import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { evaluateAutoMergeGate } from "./auto-merge-policy.mjs";
import {
	buildNeedsHumanComment,
	findOwnGateComment,
	parseStrictPrNumber,
	resolveCandidatePrNumbers,
} from "./check-auto-merge-gate.mjs";
import { inspectDiffSafety } from "./diff-safety.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..", "..");

const HEAD_SHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OLD_SHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const MAIN_SHA = "cccccccccccccccccccccccccccccccccccccccc";
const REPO_NAME = "Keita-0025/patto";
const REPO_ID = 1001;
const PR_SUITE_ID = 5001;
const MAIN_SUITE_ID = 6001;

function makeBaseContext(overrides = {}) {
	return {
		expectedRepoFullName: REPO_NAME,
		defaultBranch: "main",
		pr: {
			number: 42,
			state: "open",
			draft: false,
			mergeable: true,
			mergeable_state: "clean",
			changed_files: 1,
			labels: [],
			base: {
				ref: "main",
				repo: { id: REPO_ID, full_name: REPO_NAME },
			},
			head: {
				sha: HEAD_SHA,
				repo: { id: REPO_ID, full_name: REPO_NAME },
			},
		},
		files: [
			{
				filename: "apps/api/internal/matching/matcher.go",
				status: "modified",
				changes: 2,
				patch: "@@ -1,3 +1,4 @@\n package matching\n+// safe change\n",
			},
		],
		prCheckRuns: [
			{
				id: 10,
				name: "ci-gate",
				status: "completed",
				conclusion: "success",
				head_sha: HEAD_SHA,
				completed_at: "2026-12-28T00:05:00Z",
				app: { slug: "github-actions" },
				check_suite: { id: PR_SUITE_ID },
			},
			{
				id: 11,
				name: "CodeRabbit",
				status: "completed",
				conclusion: "success",
				head_sha: HEAD_SHA,
				completed_at: "2026-12-28T00:06:00Z",
				app: { slug: "coderabbitai" },
				check_suite: { id: 5002 },
			},
		],
		prWorkflowRuns: [
			{
				id: 100,
				path: ".github/workflows/ci.yml",
				event: "pull_request",
				head_sha: HEAD_SHA,
				status: "completed",
				conclusion: "success",
				created_at: "2026-12-28T00:01:00Z",
				check_suite_id: PR_SUITE_ID,
			},
		],
		mainHeadSha: MAIN_SHA,
		mainCheckRuns: [
			{
				id: 20,
				name: "ci-gate",
				status: "completed",
				conclusion: "success",
				head_sha: MAIN_SHA,
				completed_at: "2026-12-28T00:01:00Z",
				app: { slug: "github-actions" },
				check_suite: { id: MAIN_SUITE_ID },
			},
		],
		mainWorkflowRuns: [
			{
				id: 200,
				path: ".github/workflows/ci.yml",
				event: "push",
				head_sha: MAIN_SHA,
				status: "completed",
				conclusion: "success",
				created_at: "2026-12-28T00:00:30Z",
				check_suite_id: MAIN_SUITE_ID,
			},
		],
		reviews: [
			{
				id: 300,
				user: { login: "coderabbitai[bot]", type: "Bot" },
				state: "APPROVED",
				commit_id: HEAD_SHA,
				submitted_at: "2026-12-28T00:06:00Z",
			},
		],
		reviewThreads: [{ isResolved: true, isOutdated: false }],
		reviewThreadsComplete: true,
		...overrides,
	};
}

test("正常な同一リポジトリ PR のみ merge を許可する", () => {
	const result = evaluateAutoMergeGate(makeBaseContext());
	assert.equal(result.action, "merge");
	assert.equal(result.headSha, HEAD_SHA);
	assert.deepEqual(result.reasons, []);
});

test("CodeRabbit の最新 head 実レビューが COMMENTED でも未解決スレッド0件・check success なら許可する", () => {
	const ctx = makeBaseContext({
		reviews: [
			{
				id: 301,
				user: { login: "coderabbitai[bot]", type: "Bot" },
				state: "COMMENTED",
				commit_id: HEAD_SHA,
				submitted_at: "2026-12-28T00:06:00Z",
			},
		],
	});
	assert.equal(evaluateAutoMergeGate(ctx).action, "merge");
});

test("外部フォーク PR は危険ファイル変更を含んでも最優先で skip（ラベル・コメントなし）する", () => {
	const ctx = makeBaseContext();
	ctx.pr.head.repo = { id: 9999, full_name: "attacker/patto" };
	ctx.files = [
		{
			filename: "AGENTS.md",
			status: "modified",
			changes: 1,
			patch: "@@ -1 +1 @@\n+evil\n",
		},
	];
	const result = evaluateAutoMergeGate(ctx);
	assert.equal(result.action, "skip");
	assert.equal(result.reasons[0].code, "external_fork_pr");
});

test("削除済みフォーク（head.repo=null）や repo ID 不一致も外部 PR として skip する", () => {
	const deletedFork = makeBaseContext();
	deletedFork.pr.head.repo = null;
	assert.equal(evaluateAutoMergeGate(deletedFork).action, "skip");

	const spoofedName = makeBaseContext();
	spoofedName.pr.head.repo = { id: 9999, full_name: REPO_NAME };
	assert.equal(evaluateAutoMergeGate(spoofedName).action, "skip");
});

test("resolveCandidatePrNumbers は外部フォークを除外し workflow_dispatch 不正値を拒否する", async () => {
	const prTarget = await resolveCandidatePrNumbers({
		eventName: "pull_request_target",
		repoFullName: REPO_NAME,
		apiBase: "https://api.github.com",
		token: "unused",
		eventPayload: {
			pull_request: {
				number: 99,
				base: { repo: { id: REPO_ID, full_name: REPO_NAME } },
				head: { repo: { id: 2002, full_name: "evil/patto" } },
			},
		},
	});
	assert.deepEqual(prTarget, []);

	const wfRun = await resolveCandidatePrNumbers({
		eventName: "workflow_run",
		repoFullName: REPO_NAME,
		apiBase: "https://api.github.com",
		token: "unused",
		eventPayload: {
			workflow_run: {
				event: "pull_request",
				conclusion: "success",
				head_repository: { full_name: "evil/patto" },
				pull_requests: [{ number: 99 }],
			},
		},
	});
	assert.deepEqual(wfRun, []);

	assert.equal(parseStrictPrNumber("42"), 42);
	assert.throws(() => parseStrictPrNumber("42abc"));
	assert.throws(() => parseStrictPrNumber("0"));
	assert.throws(() => parseStrictPrNumber(""));
});

test("保護ファイル全種と patto 危険領域の変更を needs_human で停止する", () => {
	const protectedPaths = [
		"AGENTS.md",
		".coderabbit.yaml",
		".gitleaks.toml",
		".gitleaksignore",
		".github/workflows/ci.yml",
		"scripts/ci/diff-safety.mjs",
		"Makefile",
		"apps/web/biome.json",
		"apps/api/.golangci.yml",
		"apps/web/tsconfig.json",
		"apps/web/tsconfig.domain.json",
		"apps/web/vite.config.ts",
		"apps/web/index.html",
		"apps/api/internal/arch_test.go",
		"apps/web/scripts/verify-web-guards.mjs",
		"apps/web/public/_headers",
		"apps/api/go.mod",
		"apps/api/go.sum",
		"apps/web/package.json",
		"apps/web/pnpm-lock.yaml",
	];
	for (const filename of protectedPaths) {
		const res = evaluateAutoMergeGate(
			makeBaseContext({
				files: [
					{
						filename,
						status: "modified",
						changes: 1,
						patch: "@@ -1 +1 @@\n+x\n",
					},
				],
			}),
		);
		assert.equal(res.action, "needs_human", `expected needs_human for ${filename}`);
		assert.ok(
			res.reasons.some((r) => r.code === "protected_file"),
			`expected protected_file reason for ${filename}`,
		);
	}

	const highRiskPaths = [
		"apps/api/internal/adapter/turn/cloudflare.go",
		"apps/api/internal/call/call.go",
		"apps/api/internal/safety/ban.go",
		"apps/web/src/lib/callClient.ts",
		"apps/web/src/domain/callState.ts",
		"infra/network.tf",
		"terraform/imports.tf",
		"deploy/root.tf",
	];
	for (const filename of highRiskPaths) {
		const res = evaluateAutoMergeGate(
			makeBaseContext({
				files: [
					{
						filename,
						status: "modified",
						changes: 1,
						patch: "@@ -1 +1 @@\n+x\n",
					},
				],
			}),
		);
		assert.equal(res.action, "needs_human", `expected needs_human for ${filename}`);
		assert.ok(
			res.reasons.some((r) => r.code === "high_risk_path"),
			`expected high_risk_path reason for ${filename}`,
		);
	}
});

test("危険領域・保護ファイル・テストファイルからのリネーム脱出を検知する", () => {
	const renamedCallClient = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/web/src/lib/safeCopy.ts",
				previous_filename: "apps/web/src/lib/callClient.ts",
				status: "renamed",
				changes: 1,
				patch: "@@ -1 +1 @@\n+export const x = 1;\n",
			},
		],
	});
	assert.equal(renamedCallClient.safe, false);
	assert.ok(renamedCallClient.reasons.some((r) => r.code === "high_risk_path"));

	const renamedTest = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/web/src/domain/room_backup.ts",
				previous_filename: "apps/web/src/domain/room.test.ts",
				status: "renamed",
				changes: 1,
				patch: "@@ -1 +1 @@\n+export const kept = true;\n",
			},
		],
	});
	assert.equal(renamedTest.safe, false);
	assert.ok(renamedTest.reasons.some((r) => r.code === "test_file_removed"));
});

test("テスト削除・コメントアウト・純減を検知し同数リネームは誤検知しない", () => {
	const removedFile = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/api/internal/matching/matcher_test.go",
				status: "removed",
				changes: 10,
			},
		],
	});
	assert.equal(removedFile.safe, false);
	assert.ok(removedFile.reasons.some((r) => r.code === "test_file_removed"));

	const commentedOutGoSubtest = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/api/internal/matching/matcher_test.go",
				status: "modified",
				changes: 2,
				patch:
					'@@ -10,2 +10,2 @@\n-\tt.Run("case", func(t *testing.T) {})\n+\t// t.Run("case", func(t *testing.T) {})\n',
			},
		],
	});
	assert.equal(commentedOutGoSubtest.safe, false);
	assert.ok(
		commentedOutGoSubtest.reasons.some((r) => r.code === "test_case_removed"),
	);

	const reducedCases = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/web/src/domain/room.test.ts",
				status: "modified",
				changes: 5,
				patch:
					'@@ -1,6 +1,2 @@\n-test("a", () => {});\n-test("b", () => {});\n+test("a", () => {});\n',
			},
		],
	});
	assert.equal(reducedCases.safe, false);
	assert.ok(reducedCases.reasons.some((r) => r.code === "test_case_removed"));

	const renamedCase = inspectDiffSafety({
		expectedChangedFiles: 1,
		files: [
			{
				filename: "apps/api/internal/matching/matcher_test.go",
				status: "modified",
				changes: 2,
				patch:
					"@@ -1,3 +1,3 @@\n-func TestOldName(t *testing.T) {\n+func TestNewName(t *testing.T) {\n",
			},
		],
	});
	assert.equal(renamedCase.safe, true);
});

test(".skip / .only / .todo / .fixme / .skipIf / t.Skip / go:build 追加を検知する", () => {
	const cases = [
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+test.${"skip"}("x", () => {});\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+it.${"only"}("x", () => {});\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+describe.${"todo"}("x");\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+test.${"fixme"}("x", () => {});\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+test.${"skipIf"}(true)("x", () => {});\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+test("x", { ${"skip"}: true }, () => {});\n`,
		},
		{
			file: "apps/web/src/domain/room.test.ts",
			patch: `@@ -1 +1 @@\n+test["${"skip"}"]("x", () => {});\n`,
		},
		{
			file: "apps/api/internal/matching/matcher_test.go",
			patch: `@@ -1 +1 @@\n+\ts.T().${"Skip"}("flaky")\n`,
		},
		{
			file: "apps/api/internal/matching/matcher_test.go",
			patch: `@@ -1 +1 @@\n+\tt.${"Skipf"}("flaky %d", 1)\n`,
		},
		{
			file: "apps/api/internal/matching/matcher_test.go",
			patch: "@@ -1 +1 @@\n+//go:build ignore\n",
		},
	];

	for (const tc of cases) {
		const res = inspectDiffSafety({
			expectedChangedFiles: 1,
			files: [
				{
					filename: tc.file,
					status: "modified",
					changes: 1,
					patch: tc.patch,
				},
			],
		});
		assert.equal(res.safe, false, `expected detection for ${tc.patch}`);
		assert.ok(res.reasons.some((r) => r.code === "test_skip_added"));
	}
});

test("抑止ディレクティブ追加（+++開始行やCSS含む）を検知し削除行には誤反応しない", () => {
	const directives = [
		{
			file: "apps/api/internal/room/service.go",
			line: `//${"nolint"}:errcheck`,
		},
		{
			file: "apps/api/internal/room/service.go",
			line: `//${"lint:ignore"} SA1019 legacy`,
		},
		{
			file: "apps/web/src/App.tsx",
			line: `// ${"biome-ignore"} lint/suspicious/noExplicitAny: temp`,
		},
		{
			file: "apps/web/src/styles.css",
			line: `/* ${"biome-ignore"} lint/correctness/noUnknownProperty: temp */`,
		},
		{
			file: "apps/web/src/App.tsx",
			line: `++count; // @${"ts-ignore"}`,
		},
		{
			file: "apps/web/src/App.tsx",
			line: `// @${"ts-expect-error"}`,
		},
		{
			file: "apps/web/src/App.tsx",
			line: `// @${"ts-nocheck"}`,
		},
		{
			file: "apps/api/internal/room/service.go",
			line: `// #${"nosec"} G404`,
		},
	];

	for (const d of directives) {
		const addedRes = inspectDiffSafety({
			expectedChangedFiles: 1,
			files: [
				{
					filename: d.file,
					status: "modified",
					changes: 1,
					patch: `@@ -1 +1 @@\n+${d.line}\n`,
				},
			],
		});
		assert.equal(
			addedRes.safe,
			false,
			`expected suppression detection for ${d.line}`,
		);
		assert.ok(addedRes.reasons.some((r) => r.code === "suppression_added"));

		const removedRes = inspectDiffSafety({
			expectedChangedFiles: 1,
			files: [
				{
					filename: d.file,
					status: "modified",
					changes: 1,
					patch: `@@ -1 +1 @@\n-${d.line}\n+const ok = true;\n`,
				},
			],
		});
		assert.equal(removedRes.safe, true, `removing ${d.line} should be allowed`);
	}
});

test("patch 欠損・空 patch・ファイル数欠損時は Fail-Closed で needs_human にする", () => {
	for (const patch of [undefined, ""]) {
		const missingPatch = inspectDiffSafety({
			expectedChangedFiles: 1,
			files: [
				{
					filename: "apps/api/internal/room/service.go",
					status: "modified",
					changes: 500,
					patch,
				},
			],
		});
		assert.equal(missingPatch.safe, false);
		assert.ok(missingPatch.reasons.some((r) => r.code === "missing_patch"));
	}

	const truncatedList = inspectDiffSafety({
		expectedChangedFiles: 2,
		files: [
			{
				filename: "apps/api/internal/room/service.go",
				status: "modified",
				changes: 1,
				patch: "@@ -1 +1 @@\n+// ok\n",
			},
		],
	});
	assert.equal(truncatedList.safe, false);
	assert.ok(truncatedList.reasons.some((r) => r.code === "incomplete_file_list"));
});

test("CodeRabbit 偽装・rate-limit・複数 Check Run の片方失敗を拒否する", async (t) => {
	await t.test("別 App の同名 Check Run を拒否", () => {
		const ctx = makeBaseContext();
		ctx.prCheckRuns[1] = {
			...ctx.prCheckRuns[1],
			name: "CodeRabbit",
			app: { slug: "fake-coderabbit" },
		};
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "coderabbit_check_missing"));
	});

	await t.test("通常ユーザーによる login 偽装を拒否", () => {
		const ctx = makeBaseContext({
			reviews: [
				{
					id: 302,
					user: { login: "coderabbitai[bot]", type: "User" },
					state: "APPROVED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:06:00Z",
				},
			],
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "coderabbit_review_missing"));
	});

	await t.test("古い commit_id のみのレビューを拒否", () => {
		const ctx = makeBaseContext({
			reviews: [
				{
					id: 303,
					user: { login: "coderabbitai[bot]", type: "Bot" },
					state: "APPROVED",
					commit_id: OLD_SHA,
					submitted_at: "2026-12-28T00:06:00Z",
				},
			],
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "coderabbit_review_missing"));
	});

	await t.test("neutral (rate-limited) を拒否", () => {
		const ctx = makeBaseContext();
		ctx.prCheckRuns[1] = { ...ctx.prCheckRuns[1], conclusion: "neutral" };
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(
			res.reasons.some((r) => r.code === "coderabbit_check_not_success"),
		);
	});

	await t.test("複数 Check Run の片方が失敗していれば拒否", () => {
		const ctx = makeBaseContext();
		ctx.prCheckRuns.push({
			id: 12,
			name: "CodeRabbit Pre-merge",
			status: "completed",
			conclusion: "failure",
			head_sha: HEAD_SHA,
			completed_at: "2026-12-28T00:05:30Z",
			app: { slug: "coderabbitai" },
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(
			res.reasons.some((r) => r.code === "coderabbit_check_not_success"),
		);
	});
});

test("CHANGES_REQUESTED 残存・DISMISSED 混在・削除ユーザー・未解決スレッドを拒否する", async (t) => {
	await t.test("CHANGES_REQUESTED の後に COMMENTED が来ても拒否", () => {
		const ctx = makeBaseContext({
			reviews: [
				{
					id: 1,
					user: { login: "coderabbitai[bot]", type: "Bot" },
					state: "CHANGES_REQUESTED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:05:00Z",
				},
				{
					id: 2,
					user: { login: "coderabbitai[bot]", type: "Bot" },
					state: "COMMENTED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:06:00Z",
				},
			],
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "changes_requested"));
	});

	await t.test("後続の別 DISMISSED レビューが先行 CHANGES_REQUESTED を消さない", () => {
		const ctx = makeBaseContext({
			reviews: [
				{
					id: 10,
					user: { login: "alice", type: "User" },
					state: "CHANGES_REQUESTED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:04:00Z",
				},
				{
					id: 11,
					user: { login: "alice", type: "User" },
					state: "DISMISSED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:05:00Z",
				},
				{
					id: 12,
					user: { login: "coderabbitai[bot]", type: "Bot" },
					state: "APPROVED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:06:00Z",
				},
			],
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "changes_requested"));
	});

	await t.test("削除済みユーザーの CHANGES_REQUESTED も拒否", () => {
		const ctx = makeBaseContext({
			reviews: [
				{
					id: 20,
					user: null,
					state: "CHANGES_REQUESTED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:04:00Z",
				},
				{
					id: 21,
					user: { login: "coderabbitai[bot]", type: "Bot" },
					state: "APPROVED",
					commit_id: HEAD_SHA,
					submitted_at: "2026-12-28T00:06:00Z",
				},
			],
		});
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "changes_requested"));
	});

	await t.test("未解決スレッドや取得未完を拒否", () => {
		const unresolved = evaluateAutoMergeGate(
			makeBaseContext({
				reviewThreads: [
					{ isResolved: true, isOutdated: false },
					{ isResolved: false, isOutdated: true },
				],
			}),
		);
		assert.equal(unresolved.action, "wait");
		assert.ok(
			unresolved.reasons.some((r) => r.code === "unresolved_review_threads"),
		);

		const incomplete = evaluateAutoMergeGate(
			makeBaseContext({ reviewThreadsComplete: false }),
		);
		assert.equal(incomplete.action, "wait");
		assert.ok(
			incomplete.reasons.some((r) => r.code === "review_threads_incomplete"),
		);
	});
});

test("ci-gate は PR head と main HEAD の両方で ci.yml と check_suite_id 突合・成功が必須", async (t) => {
	await t.test("別 App の ci-gate 偽装を拒否", () => {
		const ctx = makeBaseContext();
		ctx.prCheckRuns[0] = {
			...ctx.prCheckRuns[0],
			app: { slug: "third-party-ci" },
		};
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "ci_gate_missing"));
	});

	await t.test("check_suite_id が ci.yml 最新 run と不一致なら拒否", () => {
		const ctx = makeBaseContext();
		ctx.prCheckRuns[0] = {
			...ctx.prCheckRuns[0],
			check_suite: { id: 999999 },
		};
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "ci_gate_missing"));
	});

	await t.test("main HEAD の ci-gate 失敗を拒否", () => {
		const ctx = makeBaseContext();
		ctx.mainCheckRuns[0] = { ...ctx.mainCheckRuns[0], conclusion: "failure" };
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait");
		assert.ok(res.reasons.some((r) => r.code === "ci_gate_not_success"));
	});

	await t.test("workflowRuns 未取得やイベント不一致を Fail-Closed で拒否", () => {
		const missingWf = evaluateAutoMergeGate(
			makeBaseContext({ prWorkflowRuns: undefined }),
		);
		assert.equal(missingWf.action, "wait");
		assert.ok(missingWf.reasons.some((r) => r.code === "ci_workflow_missing"));

		const wrongEvent = makeBaseContext();
		wrongEvent.prWorkflowRuns[0] = {
			...wrongEvent.prWorkflowRuns[0],
			event: "workflow_dispatch",
		};
		const resWrongEvent = evaluateAutoMergeGate(wrongEvent);
		assert.equal(resWrongEvent.action, "wait");
		assert.ok(
			resWrongEvent.reasons.some((r) => r.code === "ci_workflow_missing"),
		);
	});
});

test("needs-human ラベル・Draft・mergeable=false/null・mergeable_state!=clean はマージしない", () => {
	const labeled = makeBaseContext();
	labeled.pr.labels = [{ name: "needs-human" }];
	assert.equal(evaluateAutoMergeGate(labeled).action, "wait");

	const draft = makeBaseContext();
	draft.pr.draft = true;
	assert.equal(evaluateAutoMergeGate(draft).action, "wait");

	const conflict = makeBaseContext();
	conflict.pr.mergeable = false;
	assert.equal(evaluateAutoMergeGate(conflict).action, "wait");

	const unknownMergeable = makeBaseContext();
	unknownMergeable.pr.mergeable = null;
	const resNull = evaluateAutoMergeGate(unknownMergeable);
	assert.equal(resNull.action, "wait");
	assert.equal(resNull.reasons[0].code, "mergeability_unknown");

	for (const badState of ["dirty", "behind", "unstable", "unknown", "blocked"]) {
		const ctx = makeBaseContext();
		ctx.pr.mergeable_state = badState;
		const res = evaluateAutoMergeGate(ctx);
		assert.equal(res.action, "wait", `expected wait for state=${badState}`);
		assert.equal(res.reasons[0].code, "mergeable_state_not_clean");
	}
});

test("findOwnGateComment は外部ユーザーによる偽装コメントを無視し github-actions[bot] のみ選ぶ", () => {
	const marker = "<!-- patto-auto-merge-gate:needs-human -->";
	const spoofedOnly = [
		{
			id: 1,
			user: { login: "external-attacker", type: "User" },
			body: `${marker}\nspoofed`,
		},
	];
	assert.equal(findOwnGateComment(spoofedOnly), null);

	const mixed = [
		...spoofedOnly,
		{
			id: 2,
			user: { login: "github-actions[bot]", type: "Bot" },
			body: `${marker}\nreal`,
		},
	];
	assert.equal(findOwnGateComment(mixed)?.id, 2);

	const comment = buildNeedsHumanComment(HEAD_SHA, [
		{
			code: "high_risk_path",
			file: "apps/web/src/lib/callClient.ts",
			detail: "patto 危険領域の変更です",
		},
	]);
	assert.match(comment, /<!-- patto-auto-merge-gate:needs-human -->/);
	assert.match(comment, new RegExp(HEAD_SHA));
	assert.match(comment, /callClient\.ts/);
});

test("auto-merge.yml は全外部 Action を 40桁 SHA 固定し default_branch のみチェックアウトする", () => {
	const workflowPath = path.join(
		repoRoot,
		".github",
		"workflows",
		"auto-merge.yml",
	);
	const raw = readFileSync(workflowPath, "utf8");
	const usesMatches = [...raw.matchAll(/^\s*-?\s*uses:\s*([^\s#]+)/gm)];
	assert.ok(usesMatches.length >= 2, "expected at least 2 external actions");
	for (const match of usesMatches) {
		const spec = match[1];
		assert.match(
			spec,
			/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+(?:\/[A-Za-z0-9_.-]+)*@[0-9a-f]{40}$/,
			`Action is not pinned to 40-char SHA: ${spec}`,
		);
	}
	assert.match(
		raw,
		/ref:\s*\$\{\{\s*github\.event\.repository\.default_branch\s*\}\}/,
	);
	assert.match(raw, /persist-credentials:\s*false/);
	assert.match(raw, /group:\s*auto-merge-gate-\$\{\{\s*github\.repository\s*\}\}/);
	assert.doesNotMatch(raw, /\bstatuses:\s*read\b/);
});
