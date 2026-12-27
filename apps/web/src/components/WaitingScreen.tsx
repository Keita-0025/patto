import type { Notice } from "../domain/appState";
import { DEFAULT_NICKNAME } from "../domain/protocol";

interface WaitingScreenProps {
	nickname: string;
	notice: Notice | null;
	onCancel: () => void;
}

export function WaitingScreen({
	nickname,
	notice,
	onCancel,
}: WaitingScreenProps) {
	const displayName =
		nickname.trim() === "" ? DEFAULT_NICKNAME : nickname.trim();

	return (
		<main className="patto-shell patto-shell-centered">
			<section
				className="patto-card patto-waiting-card"
				aria-label="マッチング待機中"
				aria-live="polite"
			>
				<div className="patto-pulse-wrap" aria-hidden="true">
					<span className="patto-pulse-ring" />
					<span className="patto-pulse-core" />
				</div>

				<h1 className="patto-waiting-title">相手を探しています…</h1>
				<p className="patto-waiting-desc">
					「{displayName}
					」として待機しています。見つかりしだい自動でチャットが始まります。
				</p>

				{notice && (
					<div
						className={`patto-notice patto-notice-${notice.tone}`}
						role="status"
					>
						{notice.text}
					</div>
				)}

				<button
					type="button"
					className="patto-btn patto-btn-secondary patto-btn-lg"
					onClick={onCancel}
				>
					キャンセル
				</button>
			</section>
		</main>
	);
}
