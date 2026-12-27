import type { FormEvent } from "react";
import type { ConnectionStatus, Notice } from "../domain/appState";
import { DEFAULT_NICKNAME, MAX_NICKNAME_LENGTH } from "../domain/protocol";

interface TopScreenProps {
	nickname: string;
	connectionStatus: ConnectionStatus;
	notice: Notice | null;
	onNicknameChange: (value: string) => void;
	onFindPartner: () => void;
}

export function TopScreen({
	nickname,
	connectionStatus,
	notice,
	onNicknameChange,
	onFindPartner,
}: TopScreenProps) {
	const handleSubmit = (event: FormEvent) => {
		event.preventDefault();
		onFindPartner();
	};

	const isReady = connectionStatus === "open";

	return (
		<main className="patto-shell patto-shell-centered">
			<section className="patto-card patto-top-card" aria-label="トップ画面">
				<header className="patto-brand">
					<h1 className="patto-logo">
						patto<span className="patto-logo-dot">.</span>
					</h1>
					<p className="patto-tagline">
						登録なしで、ぱっと話せる匿名チャット＆音声通話
					</p>
				</header>

				{notice && (
					<div
						className={`patto-notice patto-notice-${notice.tone}`}
						role="status"
					>
						{notice.text}
					</div>
				)}

				<form className="patto-top-form" onSubmit={handleSubmit}>
					<label className="patto-field" htmlFor="patto-nickname-input">
						<span className="patto-field-label">
							ニックネーム（任意・空欄OK）
						</span>
						<input
							id="patto-nickname-input"
							type="text"
							className="patto-input"
							value={nickname}
							maxLength={MAX_NICKNAME_LENGTH}
							placeholder={DEFAULT_NICKNAME}
							autoComplete="off"
							onChange={(event) => onNicknameChange(event.target.value)}
						/>
					</label>

					<button
						type="submit"
						className="patto-btn patto-btn-primary patto-btn-lg"
						disabled={!isReady}
					>
						{isReady ? "相手を探す" : "サーバーに接続中…"}
					</button>
				</form>

				<ul className="patto-assurance-list">
					<li>アカウント登録不要・すぐに1対1でスタート</li>
					<li>チャット履歴は保存されません</li>
					<li>音声通話も中継サーバー経由で安全に接続</li>
				</ul>
			</section>
		</main>
	);
}
