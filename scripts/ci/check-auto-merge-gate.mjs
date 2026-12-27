import { readFileSync } from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import {
	evaluateAutoMergeGate,
	isSameRepositoryPr,
} from "./auto-merge-policy.mjs";

const NEEDS_HUMAN_LABEL = "needs-human";
const NEEDS_HUMAN_LABEL_COLOR = "d93f0b";
const NEEDS_HUMAN_LABEL_DESC = "人間による確認が必要な変更（自動マージ停止）";
const GATE_COMMENT_MARKER = "<!-- patto-auto-merge-gate:needs-human -->";
const ACTIONS_BOT_LOGIN = "github-actions[bot]";
const STRICT_POSITIVE_INT_RE = /^[1-9][0-9]*$/;
const MAX_PAGINATION_PAGES = 50;
const MERGEABILITY_RETRY_MAX = 3;
const MERGEABILITY_RETRY_DELAY_MS = 2000;

function splitRepoFullName(fullName) {
	if (typeof fullName !== "string") {
		throw new Error("GITHUB_REPOSITORY is missing");
	}
	const parts = fullName.split("/");
	if (parts.length !== 2 || !parts[0] || !parts[1]) {
		throw new Error(`Invalid GITHUB_REPOSITORY: ${fullName}`);
	}
	return { owner: parts[0], repo: parts[1] };
}

export function parseStrictPrNumber(raw) {
	const trimmed = String(raw ?? "").trim();
	if (!STRICT_POSITIVE_INT_RE.test(trimmed)) {
		throw new Error(`Invalid pr_number input: "${raw}"`);
	}
	const num = Number(trimmed);
	if (!Number.isSafeInteger(num) || num <= 0) {
		throw new Error(`Out-of-range pr_number input: "${raw}"`);
	}
	return num;
}

async function githubRequest(token, url, { method = "GET", body } = {}) {
	const res = await fetch(url, {
		method,
		headers: {
			Accept: "application/vnd.github+json",
			Authorization: `Bearer ${token}`,
			"X-GitHub-Api-Version": "2022-11-28",
			...(body !== undefined ? { "Content-Type": "application/json" } : {}),
		},
		...(body !== undefined ? { body: JSON.stringify(body) } : {}),
	});

	const text = await res.text();
	let data = null;
	if (text !== "") {
		try {
			data = JSON.parse(text);
		} catch {
			data = text;
		}
	}
	return { ok: res.ok, status: res.status, headers: res.headers, data };
}

async function githubJson(token, url, options) {
	const res = await githubRequest(token, url, options);
	if (!res.ok) {
		const message =
			typeof res.data === "object" && res.data?.message
				? res.data.message
				: String(res.data ?? "");
		throw new Error(`GitHub API ${res.status} for ${url}: ${message}`);
	}
	return res.data;
}

async function githubPaginate(token, initialUrl, extractItems) {
	const items = [];
	let url = initialUrl;
	let pageCount = 0;

	while (url && pageCount < MAX_PAGINATION_PAGES) {
		pageCount++;
		const res = await githubRequest(token, url);
		if (!res.ok) {
			throw new Error(`GitHub API ${res.status} for ${url}`);
		}
		const batch = extractItems ? extractItems(res.data) : res.data;
		if (!Array.isArray(batch)) {
			throw new Error(`Unexpected non-array response from ${url}`);
		}
		items.push(...batch);
		const link = res.headers.get("link") ?? "";
		const nextMatch = link.match(/<([^>]+)>;\s*rel="next"/);
		url = nextMatch ? nextMatch[1] : null;
	}

	if (url) {
		throw new Error(
			`Pagination limit (${MAX_PAGINATION_PAGES} pages) exceeded for ${initialUrl}; failing closed`,
		);
	}

	return items;
}

async function fetchAllReviewThreads(token, apiBase, owner, repo, prNumber) {
	const graphqlUrl = `${apiBase.replace(/\/+$/, "")}/graphql`;
	const threads = [];
	let cursor = null;
	let hasNextPage = true;
	let pages = 0;

	const query = `
		query($owner: String!, $repo: String!, $prNumber: Int!, $cursor: String) {
			repository(owner: $owner, name: $repo) {
				pullRequest(number: $prNumber) {
					reviewThreads(first: 100, after: $cursor) {
						pageInfo {
							hasNextPage
							endCursor
						}
						nodes {
							isResolved
							isOutdated
						}
					}
				}
			}
		}
	`;

	while (hasNextPage && pages < MAX_PAGINATION_PAGES) {
		pages++;
		const res = await githubJson(token, graphqlUrl, {
			method: "POST",
			body: {
				query,
				variables: { owner, repo, prNumber, cursor },
			},
		});
		if (Array.isArray(res?.errors) && res.errors.length > 0) {
			throw new Error(`GraphQL error: ${res.errors[0].message}`);
		}
		const conn = res?.data?.repository?.pullRequest?.reviewThreads;
		if (!conn || !Array.isArray(conn.nodes)) {
			return { threads: [], complete: false };
		}
		threads.push(...conn.nodes);
		hasNextPage = conn.pageInfo?.hasNextPage === true;
		cursor = conn.pageInfo?.endCursor ?? null;
	}

	return { threads, complete: !hasNextPage };
}

async function resolvePrNumbersByHeadSha({
	token,
	apiBase,
	owner,
	repo,
	repoFullName,
	headSha,
}) {
	if (!headSha) {
		return [];
	}
	const prs = await githubPaginate(
		token,
		`${apiBase}/repos/${owner}/${repo}/commits/${encodeURIComponent(headSha)}/pulls?per_page=100`,
	);
	return prs
		.filter(
			(pr) =>
				pr?.state === "open" &&
				isSameRepositoryPr(pr, repoFullName) &&
				pr.head?.sha === headSha,
		)
		.map((pr) => pr.number);
}

export async function resolveCandidatePrNumbers({
	eventName,
	eventPayload,
	inputPrNumber,
	repoFullName,
	defaultBranch = "main",
	apiBase,
	token,
}) {
	const { owner, repo } = splitRepoFullName(repoFullName);
	const numbers = new Set();

	if (eventName === "workflow_dispatch") {
		numbers.add(parseStrictPrNumber(inputPrNumber));
		return [...numbers];
	}

	if (eventName === "pull_request_target") {
		const pr = eventPayload?.pull_request;
		if (!isSameRepositoryPr(pr, repoFullName)) {
			return [];
		}
		if (Number.isInteger(pr?.number) && pr.number > 0) {
			numbers.add(pr.number);
		}
		return [...numbers];
	}

	if (eventName === "workflow_run") {
		const wfRun = eventPayload?.workflow_run;
		if (wfRun?.conclusion !== "success") {
			return [];
		}
		if (
			wfRun?.head_repository?.full_name?.toLowerCase() !==
			repoFullName.toLowerCase()
		) {
			return [];
		}
		if (wfRun?.event === "push" && wfRun?.head_branch === defaultBranch) {
			const openPrs = await githubPaginate(
				token,
				`${apiBase}/repos/${owner}/${repo}/pulls?state=open&base=${encodeURIComponent(defaultBranch)}&per_page=100`,
			);
			for (const pr of openPrs) {
				if (isSameRepositoryPr(pr, repoFullName) && pr.draft !== true) {
					numbers.add(pr.number);
				}
			}
			return [...numbers];
		}
		if (wfRun?.event !== "pull_request") {
			return [];
		}
		for (const pr of wfRun?.pull_requests ?? []) {
			if (Number.isInteger(pr?.number) && pr.number > 0) {
				numbers.add(pr.number);
			}
		}
		if (numbers.size === 0 && wfRun?.head_branch) {
			const headRef = encodeURIComponent(`${owner}:${wfRun.head_branch}`);
			const openPrs = await githubPaginate(
				token,
				`${apiBase}/repos/${owner}/${repo}/pulls?state=open&head=${headRef}&per_page=100`,
			);
			for (const pr of openPrs) {
				if (
					isSameRepositoryPr(pr, repoFullName) &&
					pr.head?.sha === wfRun.head_sha
				) {
					numbers.add(pr.number);
				}
			}
		}
		if (numbers.size === 0 && wfRun?.head_sha) {
			const matched = await resolvePrNumbersByHeadSha({
				token,
				apiBase,
				owner,
				repo,
				repoFullName,
				headSha: wfRun.head_sha,
			});
			for (const n of matched) {
				numbers.add(n);
			}
		}
		return [...numbers];
	}

	if (eventName === "check_suite") {
		const suite = eventPayload?.check_suite;
		if (
			suite?.app?.slug !== "coderabbitai" ||
			suite?.conclusion !== "success"
		) {
			return [];
		}
		for (const pr of suite?.pull_requests ?? []) {
			if (Number.isInteger(pr?.number) && pr.number > 0) {
				numbers.add(pr.number);
			}
		}
		if (numbers.size === 0 && suite?.head_branch) {
			const headRef = encodeURIComponent(`${owner}:${suite.head_branch}`);
			const openPrs = await githubPaginate(
				token,
				`${apiBase}/repos/${owner}/${repo}/pulls?state=open&head=${headRef}&per_page=100`,
			);
			for (const pr of openPrs) {
				if (
					isSameRepositoryPr(pr, repoFullName) &&
					pr.head?.sha === suite.head_sha
				) {
					numbers.add(pr.number);
				}
			}
		}
		if (numbers.size === 0 && suite?.head_sha) {
			const matched = await resolvePrNumbersByHeadSha({
				token,
				apiBase,
				owner,
				repo,
				repoFullName,
				headSha: suite.head_sha,
			});
			for (const n of matched) {
				numbers.add(n);
			}
		}
		return [...numbers];
	}

	return [];
}

export function buildNeedsHumanComment(headSha, reasons) {
	const lines = [
		GATE_COMMENT_MARKER,
		"### 自動マージ停止（`needs-human`）",
		"",
		`対象コミット: \`${headSha}\``,
		"",
		"以下の理由により Fail-Closed ゲートが自動マージを停止しました。人間によるレビュー後に手動マージしてください。",
		"",
	];
	for (const r of reasons) {
		const filePart = r.file ? `\`${r.file}\`: ` : "";
		lines.push(`- [${r.code}] ${filePart}${r.detail}`);
	}
	return lines.join("\n");
}

export function findOwnGateComment(comments) {
	if (!Array.isArray(comments)) {
		return null;
	}
	const owned = comments.filter(
		(c) =>
			c?.user?.type === "Bot" &&
			typeof c?.user?.login === "string" &&
			c.user.login.toLowerCase() === ACTIONS_BOT_LOGIN &&
			typeof c?.body === "string" &&
			c.body.includes(GATE_COMMENT_MARKER),
	);
	return owned.length > 0 ? owned[owned.length - 1] : null;
}

async function applyNeedsHuman(
	token,
	apiBase,
	owner,
	repo,
	pr,
	headSha,
	reasons,
) {
	const prNumber = pr.number;
	const alreadyLabeled = Array.isArray(pr.labels)
		? pr.labels.some(
				(l) =>
					typeof l?.name === "string" &&
					l.name.toLowerCase() === NEEDS_HUMAN_LABEL,
			)
		: false;

	if (!alreadyLabeled) {
		const labelRes = await githubRequest(
			token,
			`${apiBase}/repos/${owner}/${repo}/labels/${encodeURIComponent(NEEDS_HUMAN_LABEL)}`,
		);
		if (labelRes.status === 404) {
			const createRes = await githubRequest(
				token,
				`${apiBase}/repos/${owner}/${repo}/labels`,
				{
					method: "POST",
					body: {
						name: NEEDS_HUMAN_LABEL,
						color: NEEDS_HUMAN_LABEL_COLOR,
						description: NEEDS_HUMAN_LABEL_DESC,
					},
				},
			);
			if (!createRes.ok && createRes.status !== 422) {
				throw new Error(
					`Failed to create label ${NEEDS_HUMAN_LABEL}: HTTP ${createRes.status}`,
				);
			}
		} else if (!labelRes.ok) {
			throw new Error(
				`Failed to inspect label ${NEEDS_HUMAN_LABEL}: HTTP ${labelRes.status}`,
			);
		}

		await githubJson(
			token,
			`${apiBase}/repos/${owner}/${repo}/issues/${prNumber}/labels`,
			{
				method: "POST",
				body: { labels: [NEEDS_HUMAN_LABEL] },
			},
		);
	}

	const body = buildNeedsHumanComment(headSha, reasons);
	const comments = await githubPaginate(
		token,
		`${apiBase}/repos/${owner}/${repo}/issues/${prNumber}/comments?per_page=100`,
	);
	const existing = findOwnGateComment(comments);

	if (existing) {
		if (existing.body === body) {
			console.log(
				`[auto-merge-gate] PR #${prNumber}: needs-human comment already up to date`,
			);
			return;
		}
		await githubJson(
			token,
			`${apiBase}/repos/${owner}/${repo}/issues/comments/${existing.id}`,
			{
				method: "PATCH",
				body: { body },
			},
		);
		return;
	}

	await githubJson(
		token,
		`${apiBase}/repos/${owner}/${repo}/issues/${prNumber}/comments`,
		{
			method: "POST",
			body: { body },
		},
	);
}

async function fetchPullRequestWithMergeability(
	token,
	apiBase,
	owner,
	repo,
	prNumber,
	repoFullName,
	defaultBranch,
) {
	let pr = await githubJson(
		token,
		`${apiBase}/repos/${owner}/${repo}/pulls/${prNumber}`,
	);
	if (
		!isSameRepositoryPr(pr, repoFullName) ||
		pr.state !== "open" ||
		pr.base?.ref !== defaultBranch ||
		pr.draft === true
	) {
		return pr;
	}
	for (
		let attempt = 0;
		pr.mergeable === null && attempt < MERGEABILITY_RETRY_MAX;
		attempt++
	) {
		await delay(MERGEABILITY_RETRY_DELAY_MS);
		pr = await githubJson(
			token,
			`${apiBase}/repos/${owner}/${repo}/pulls/${prNumber}`,
		);
	}
	return pr;
}

async function processPullRequest({
	token,
	apiBase,
	repoFullName,
	defaultBranch,
	prNumber,
}) {
	const { owner, repo } = splitRepoFullName(repoFullName);
	const pr = await fetchPullRequestWithMergeability(
		token,
		apiBase,
		owner,
		repo,
		prNumber,
		repoFullName,
		defaultBranch,
	);

	// Priority #1: Reject external fork PRs before fetching files, checks, or reviews.
	if (!isSameRepositoryPr(pr, repoFullName)) {
		console.log(
			`[auto-merge-gate] PR #${prNumber}: skipped external fork PR without side effects`,
		);
		return;
	}

	if (pr.state !== "open" || pr.base?.ref !== defaultBranch) {
		console.log(
			`[auto-merge-gate] PR #${prNumber}: skipped (state=${pr.state}, base=${pr.base?.ref})`,
		);
		return;
	}

	const headSha = pr.head?.sha;
	const [
		files,
		prCheckRuns,
		prWorkflowRuns,
		mainRef,
		reviews,
		threadResult,
	] = await Promise.all([
		githubPaginate(
			token,
			`${apiBase}/repos/${owner}/${repo}/pulls/${prNumber}/files?per_page=100`,
		),
		githubPaginate(
			token,
			`${apiBase}/repos/${owner}/${repo}/commits/${headSha}/check-runs?per_page=100`,
			(d) => d?.check_runs,
		),
		githubPaginate(
			token,
			`${apiBase}/repos/${owner}/${repo}/actions/workflows/ci.yml/runs?head_sha=${encodeURIComponent(headSha)}&per_page=100`,
			(d) => d?.workflow_runs,
		),
		githubJson(
			token,
			`${apiBase}/repos/${owner}/${repo}/git/ref/heads/${encodeURIComponent(defaultBranch)}`,
		),
		githubPaginate(
			token,
			`${apiBase}/repos/${owner}/${repo}/pulls/${prNumber}/reviews?per_page=100`,
		),
		fetchAllReviewThreads(token, apiBase, owner, repo, prNumber),
	]);

	const mainHeadSha = mainRef?.object?.sha;
	const [mainCheckRuns, mainWorkflowRuns] = mainHeadSha
		? await Promise.all([
				githubPaginate(
					token,
					`${apiBase}/repos/${owner}/${repo}/commits/${mainHeadSha}/check-runs?per_page=100`,
					(d) => d?.check_runs,
				),
				githubPaginate(
					token,
					`${apiBase}/repos/${owner}/${repo}/actions/workflows/ci.yml/runs?head_sha=${encodeURIComponent(mainHeadSha)}&per_page=100`,
					(d) => d?.workflow_runs,
				),
			])
		: [[], []];

	const decision = evaluateAutoMergeGate({
		pr,
		expectedRepoFullName: repoFullName,
		defaultBranch,
		files,
		prCheckRuns,
		prWorkflowRuns,
		mainHeadSha,
		mainCheckRuns,
		mainWorkflowRuns,
		reviews,
		reviewThreads: threadResult.threads,
		reviewThreadsComplete: threadResult.complete,
	});

	console.log(
		`[auto-merge-gate] PR #${prNumber} (${headSha?.slice(0, 7) ?? "unknown"}): action=${decision.action}`,
	);
	for (const r of decision.reasons) {
		console.log(
			`  - [${r.code}] ${r.file ? `${r.file}: ` : ""}${r.detail}`,
		);
	}

	if (decision.action === "skip" || decision.action === "wait") {
		return;
	}

	if (decision.action === "needs_human") {
		await applyNeedsHuman(
			token,
			apiBase,
			owner,
			repo,
			pr,
			decision.headSha,
			decision.reasons,
		);
		console.log(
			`[auto-merge-gate] PR #${prNumber}: labeled ${NEEDS_HUMAN_LABEL} and halted auto-merge`,
		);
		return;
	}

	if (decision.action === "merge") {
		const mergeRes = await githubRequest(
			token,
			`${apiBase}/repos/${owner}/${repo}/pulls/${prNumber}/merge`,
			{
				method: "PUT",
				body: {
					merge_method: "squash",
					sha: decision.headSha,
				},
			},
		);
		if (!mergeRes.ok) {
			const msg =
				typeof mergeRes.data === "object" && mergeRes.data?.message
					? mergeRes.data.message
					: String(mergeRes.data ?? "");
			if (mergeRes.status === 405 || mergeRes.status === 409) {
				console.log(
					`[auto-merge-gate] PR #${prNumber}: merge declined by GitHub (HTTP ${mergeRes.status}): ${msg}`,
				);
				return;
			}
			throw new Error(
				`Merge API failed for PR #${prNumber} (HTTP ${mergeRes.status}): ${msg}`,
			);
		}
		console.log(
			`[auto-merge-gate] PR #${prNumber}: squash merged pinned SHA ${decision.headSha}`,
		);
	}
}

async function main() {
	const token = process.env.GITHUB_TOKEN;
	const repoFullName = process.env.GITHUB_REPOSITORY;
	const eventName = process.env.GITHUB_EVENT_NAME;
	const eventPath = process.env.GITHUB_EVENT_PATH;
	const apiBase = (
		process.env.GITHUB_API_URL || "https://api.github.com"
	).replace(/\/+$/, "");
	const defaultBranch = process.env.DEFAULT_BRANCH || "main";
	const inputPrNumber = process.env.INPUT_PR_NUMBER || "";

	if (!token) {
		throw new Error("GITHUB_TOKEN is required");
	}
	if (!repoFullName || !eventName || !eventPath) {
		throw new Error(
			"GITHUB_REPOSITORY, GITHUB_EVENT_NAME, and GITHUB_EVENT_PATH are required",
		);
	}

	const eventPayload = JSON.parse(readFileSync(eventPath, "utf8"));
	const prNumbers = await resolveCandidatePrNumbers({
		eventName,
		eventPayload,
		inputPrNumber,
		repoFullName,
		defaultBranch,
		apiBase,
		token,
	});

	if (prNumbers.length === 0) {
		console.log(
			`[auto-merge-gate] No eligible same-repository PRs found for event ${eventName}`,
		);
		return;
	}

	for (const prNumber of prNumbers) {
		await processPullRequest({
			token,
			apiBase,
			repoFullName,
			defaultBranch,
			prNumber,
		});
	}
}

if (
	process.argv[1] &&
	import.meta.url === pathToFileURL(process.argv[1]).href
) {
	main().catch((err) => {
		console.error(`[auto-merge-gate] FAIL: ${err.message}`);
		process.exit(1);
	});
}
