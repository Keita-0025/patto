import { inspectDiffSafety } from "./diff-safety.mjs";

const SHA_40_RE = /^[0-9a-f]{40}$/i;
const NEEDS_HUMAN_LABEL = "needs-human";
const CODERABBIT_BOT_LOGIN = "coderabbitai[bot]";
const CODERABBIT_APP_SLUG = "coderabbitai";
const GITHUB_ACTIONS_APP_SLUG = "github-actions";
const CI_GATE_CHECK_NAME = "ci-gate";
const CI_WORKFLOW_PATH = ".github/workflows/ci.yml";
const ALLOWED_MERGEABLE_STATES = new Set(["clean", "has_hooks"]);

export function isValidCommitSha(sha) {
	return typeof sha === "string" && SHA_40_RE.test(sha);
}

export function isSameRepositoryPr(pr, expectedRepoFullName) {
	const baseFullName = pr?.base?.repo?.full_name;
	const headFullName = pr?.head?.repo?.full_name;
	const baseRepoId = pr?.base?.repo?.id;
	const headRepoId = pr?.head?.repo?.id;

	if (
		typeof baseFullName !== "string" ||
		baseFullName.trim() === "" ||
		typeof headFullName !== "string" ||
		headFullName.trim() === ""
	) {
		return false;
	}
	if (baseFullName.toLowerCase() !== headFullName.toLowerCase()) {
		return false;
	}
	if (
		typeof baseRepoId !== "number" ||
		typeof headRepoId !== "number" ||
		baseRepoId !== headRepoId
	) {
		return false;
	}
	if (
		typeof expectedRepoFullName === "string" &&
		expectedRepoFullName.trim() !== "" &&
		baseFullName.toLowerCase() !== expectedRepoFullName.toLowerCase()
	) {
		return false;
	}
	return true;
}

export function isCodeRabbitReviewer(user) {
	return (
		user?.type === "Bot" &&
		typeof user?.login === "string" &&
		user.login.toLowerCase() === CODERABBIT_BOT_LOGIN
	);
}

function sortByTimeThenIdDesc(items, timeField) {
	return [...items].sort((a, b) => {
		const ta = Date.parse(a?.[timeField] ?? "") || 0;
		const tb = Date.parse(b?.[timeField] ?? "") || 0;
		if (tb !== ta) {
			return tb - ta;
		}
		return (Number(b?.id) || 0) - (Number(a?.id) || 0);
	});
}

function sortByTimeThenIdAsc(items, timeField) {
	return [...items].sort((a, b) => {
		const ta = Date.parse(a?.[timeField] ?? "") || 0;
		const tb = Date.parse(b?.[timeField] ?? "") || 0;
		if (ta !== tb) {
			return ta - tb;
		}
		return (Number(a?.id) || 0) - (Number(b?.id) || 0);
	});
}

export function evaluateCiGate({
	checkRuns,
	workflowRuns,
	targetSha,
	expectedEvent,
	label,
}) {
	const prefix = label ? `${label}: ` : "";
	if (!isValidCommitSha(targetSha)) {
		return {
			ok: false,
			reason: {
				code: "invalid_sha",
				detail: `${prefix}対象 SHA が不正です`,
			},
		};
	}

	if (!Array.isArray(workflowRuns)) {
		return {
			ok: false,
			reason: {
				code: "ci_workflow_missing",
				detail: `${prefix}CI ワークフロー実行履歴を取得できませんでした`,
			},
		};
	}

	const matchingWorkflows = workflowRuns.filter(
		(run) =>
			run?.path === CI_WORKFLOW_PATH &&
			run?.head_sha === targetSha &&
			(!expectedEvent || run?.event === expectedEvent),
	);

	if (matchingWorkflows.length === 0) {
		return {
			ok: false,
			reason: {
				code: "ci_workflow_missing",
				detail: `${prefix}${CI_WORKFLOW_PATH} の実行履歴がありません`,
			},
		};
	}

	if (matchingWorkflows.some((run) => run.status !== "completed")) {
		return {
			ok: false,
			reason: {
				code: "ci_workflow_in_progress",
				detail: `${prefix}${CI_WORKFLOW_PATH} が実行中です`,
			},
		};
	}

	const latestWorkflow = sortByTimeThenIdDesc(
		matchingWorkflows,
		"created_at",
	)[0];
	if (latestWorkflow.conclusion !== "success") {
		return {
			ok: false,
			reason: {
				code: "ci_workflow_not_success",
				detail: `${prefix}最新の ${CI_WORKFLOW_PATH} が成功していません（${latestWorkflow.conclusion ?? "unknown"}）`,
			},
		};
	}

	if (typeof latestWorkflow.check_suite_id !== "number") {
		return {
			ok: false,
			reason: {
				code: "ci_workflow_missing",
				detail: `${prefix}最新の ${CI_WORKFLOW_PATH} に check_suite_id がありません`,
			},
		};
	}

	if (!Array.isArray(checkRuns)) {
		return {
			ok: false,
			reason: {
				code: "ci_gate_missing",
				detail: `${prefix}check-runs を取得できませんでした`,
			},
		};
	}

	const matchingChecks = checkRuns.filter(
		(run) =>
			run?.name === CI_GATE_CHECK_NAME &&
			run?.app?.slug === GITHUB_ACTIONS_APP_SLUG &&
			run?.head_sha === targetSha &&
			run?.check_suite?.id === latestWorkflow.check_suite_id,
	);

	if (matchingChecks.length === 0) {
		return {
			ok: false,
			reason: {
				code: "ci_gate_missing",
				detail: `${prefix}${CI_WORKFLOW_PATH} の最新実行に紐づく ci-gate が見つかりません`,
			},
		};
	}

	if (matchingChecks.some((run) => run.status !== "completed")) {
		return {
			ok: false,
			reason: {
				code: "ci_gate_in_progress",
				detail: `${prefix}ci-gate が実行中です`,
			},
		};
	}

	const latestCheck = sortByTimeThenIdDesc(matchingChecks, "completed_at")[0];
	if (latestCheck.conclusion !== "success") {
		return {
			ok: false,
			reason: {
				code: "ci_gate_not_success",
				detail: `${prefix}最新の ci-gate が成功していません（${latestCheck.conclusion ?? "unknown"}）`,
			},
		};
	}

	return { ok: true, reason: null };
}

export function evaluateCodeRabbitReview({
	reviews,
	checkRuns,
	reviewThreads,
	reviewThreadsComplete = true,
	headSha,
}) {
	if (!isValidCommitSha(headSha)) {
		return {
			ok: false,
			reason: {
				code: "invalid_head_sha",
				detail: "PR の head SHA が不正です",
			},
		};
	}

	if (reviewThreadsComplete !== true || !Array.isArray(reviewThreads)) {
		return {
			ok: false,
			reason: {
				code: "review_threads_incomplete",
				detail: "レビュースレッド一覧を完全に取得できなかったため停止します",
			},
		};
	}

	const unresolvedThreads = reviewThreads.filter(
		(thread) => thread?.isResolved !== true,
	);
	if (unresolvedThreads.length > 0) {
		return {
			ok: false,
			reason: {
				code: "unresolved_review_threads",
				detail: `未解決のレビュースレッドが ${unresolvedThreads.length} 件残っています`,
			},
		};
	}

	if (!Array.isArray(reviews)) {
		return {
			ok: false,
			reason: {
				code: "reviews_missing",
				detail: "PR レビュー一覧を取得できませんでした",
			},
		};
	}

	// GitHub mutates dismissed reviews in-place to state=DISMISSED with their original submitted_at;
	// ignore DISMISSED so an older/newer dismissed review never overwrites an active CHANGES_REQUESTED.
	const effectiveStateByReviewer = new Map();
	const anonymousChangeRequests = [];
	for (const review of sortByTimeThenIdAsc(reviews, "submitted_at")) {
		if (review?.state === "DISMISSED") {
			continue;
		}
		const login = review?.user?.login?.toLowerCase();
		if (!login) {
			if (review?.state === "CHANGES_REQUESTED") {
				anonymousChangeRequests.push("unknown");
			}
			continue;
		}
		if (
			review.state === "APPROVED" ||
			review.state === "CHANGES_REQUESTED"
		) {
			effectiveStateByReviewer.set(login, review.state);
		}
	}

	const requestingChanges = [...anonymousChangeRequests];
	for (const [login, state] of effectiveStateByReviewer.entries()) {
		if (state === "CHANGES_REQUESTED") {
			requestingChanges.push(login);
		}
	}
	if (requestingChanges.length > 0) {
		return {
			ok: false,
			reason: {
				code: "changes_requested",
				detail: `CHANGES_REQUESTED が残っています（${requestingChanges.join(", ")}）`,
			},
		};
	}

	const headCodeRabbitReviews = sortByTimeThenIdAsc(
		reviews.filter(
			(review) =>
				isCodeRabbitReviewer(review?.user) && review?.commit_id === headSha,
		),
		"submitted_at",
	);

	const completedHeadReview = headCodeRabbitReviews.some(
		(review) =>
			review.state === "APPROVED" || review.state === "COMMENTED",
	);
	if (!completedHeadReview) {
		return {
			ok: false,
			reason: {
				code: "coderabbit_review_missing",
				detail: `最新 head (${headSha.slice(0, 7)}) に対する ${CODERABBIT_BOT_LOGIN} の実レビュー完了が確認できません`,
			},
		};
	}

	if (!Array.isArray(checkRuns)) {
		return {
			ok: false,
			reason: {
				code: "coderabbit_check_missing",
				detail: "CodeRabbit の Check Run を取得できませんでした",
			},
		};
	}

	const codeRabbitChecks = checkRuns.filter(
		(run) =>
			run?.app?.slug === CODERABBIT_APP_SLUG && run?.head_sha === headSha,
	);
	if (codeRabbitChecks.length === 0) {
		return {
			ok: false,
			reason: {
				code: "coderabbit_check_missing",
				detail: `app.slug=${CODERABBIT_APP_SLUG} の Check Run が最新 head に存在しません`,
			},
		};
	}

	if (codeRabbitChecks.some((run) => run.status !== "completed")) {
		return {
			ok: false,
			reason: {
				code: "coderabbit_check_in_progress",
				detail: "CodeRabbit の Check Run が実行中です",
			},
		};
	}

	const checksByName = new Map();
	for (const run of codeRabbitChecks) {
		const key = typeof run.name === "string" ? run.name : "";
		const list = checksByName.get(key) ?? [];
		list.push(run);
		checksByName.set(key, list);
	}

	for (const [name, runs] of checksByName.entries()) {
		const latest = sortByTimeThenIdDesc(runs, "completed_at")[0];
		if (latest.conclusion !== "success") {
			return {
				ok: false,
				reason: {
					code: "coderabbit_check_not_success",
					detail: `CodeRabbit の Check Run (${name || "unnamed"}) が成功していません（${latest.conclusion ?? "unknown"}）`,
				},
			};
		}
	}

	return { ok: true, reason: null };
}

export function evaluateAutoMergeGate({
	pr,
	expectedRepoFullName,
	defaultBranch = "main",
	files,
	prCheckRuns,
	prWorkflowRuns,
	mainHeadSha,
	mainCheckRuns,
	mainWorkflowRuns,
	reviews,
	reviewThreads,
	reviewThreadsComplete = true,
}) {
	if (!isSameRepositoryPr(pr, expectedRepoFullName)) {
		return {
			action: "skip",
			headSha: null,
			reasons: [
				{
					code: "external_fork_pr",
					detail: "外部フォーク PR のため自動マージ・ラベル・コメントを行わずスキップします",
				},
			],
		};
	}

	if (pr.state !== "open") {
		return {
			action: "skip",
			headSha: pr.head?.sha ?? null,
			reasons: [
				{
					code: "pr_not_open",
					detail: `PR 状態が open ではありません（${pr.state ?? "unknown"}）`,
				},
			],
		};
	}

	if (pr.base?.ref !== defaultBranch) {
		return {
			action: "skip",
			headSha: pr.head?.sha ?? null,
			reasons: [
				{
					code: "non_default_base_branch",
					detail: `ベースブランチが ${defaultBranch} ではありません（${pr.base?.ref ?? "unknown"}）`,
				},
			],
		};
	}

	if (pr.draft === true) {
		return {
			action: "wait",
			headSha: pr.head?.sha ?? null,
			reasons: [
				{
					code: "pr_is_draft",
					detail: "Draft PR のため待機します",
				},
			],
		};
	}

	const headSha = pr.head?.sha;
	if (!isValidCommitSha(headSha)) {
		return {
			action: "wait",
			headSha: null,
			reasons: [
				{
					code: "invalid_head_sha",
					detail: "PR の head SHA が不正です",
				},
			],
		};
	}

	const diffSafety = inspectDiffSafety({
		files,
		expectedChangedFiles: pr.changed_files,
	});
	if (!diffSafety.safe) {
		return {
			action: "needs_human",
			headSha,
			reasons: diffSafety.reasons,
		};
	}

	const hasNeedsHumanLabel = Array.isArray(pr.labels)
		? pr.labels.some(
				(label) =>
					typeof label?.name === "string" &&
					label.name.toLowerCase() === NEEDS_HUMAN_LABEL,
			)
		: false;
	if (hasNeedsHumanLabel) {
		return {
			action: "wait",
			headSha,
			reasons: [
				{
					code: "needs_human_label_present",
					detail: `${NEEDS_HUMAN_LABEL} ラベルが付与されているため自動マージを停止しています`,
				},
			],
		};
	}

	if (pr.mergeable !== true) {
		return {
			action: "wait",
			headSha,
			reasons: [
				{
					code:
						pr.mergeable === false
							? "merge_conflict"
							: "mergeability_unknown",
					detail:
						pr.mergeable === false
							? "コンフリクトまたはマージ不可状態のため待機します"
							: "マージ可否（mergeable）が未確定のため待機します",
				},
			],
		};
	}

	const mergeableState =
		typeof pr.mergeable_state === "string"
			? pr.mergeable_state.toLowerCase()
			: "";
	if (!ALLOWED_MERGEABLE_STATES.has(mergeableState)) {
		return {
			action: "wait",
			headSha,
			reasons: [
				{
					code: "mergeable_state_not_clean",
					detail: `mergeable_state がマージ可能状態ではありません（${mergeableState || "unknown"}）`,
				},
			],
		};
	}

	const waitReasons = [];

	const prCi = evaluateCiGate({
		checkRuns: prCheckRuns,
		workflowRuns: prWorkflowRuns,
		targetSha: headSha,
		expectedEvent: "pull_request",
		label: "PR head",
	});
	if (!prCi.ok && prCi.reason) {
		waitReasons.push(prCi.reason);
	}

	const mainCi = evaluateCiGate({
		checkRuns: mainCheckRuns,
		workflowRuns: mainWorkflowRuns,
		targetSha: mainHeadSha,
		expectedEvent: "push",
		label: `${defaultBranch} HEAD`,
	});
	if (!mainCi.ok && mainCi.reason) {
		waitReasons.push(mainCi.reason);
	}

	const codeRabbit = evaluateCodeRabbitReview({
		reviews,
		checkRuns: prCheckRuns,
		reviewThreads,
		reviewThreadsComplete,
		headSha,
	});
	if (!codeRabbit.ok && codeRabbit.reason) {
		waitReasons.push(codeRabbit.reason);
	}

	if (waitReasons.length > 0) {
		return {
			action: "wait",
			headSha,
			reasons: waitReasons,
		};
	}

	return {
		action: "merge",
		headSha,
		reasons: [],
	};
}
