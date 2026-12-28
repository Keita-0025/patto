import type { FormEvent } from "react";
import type { ConnectionStatus, Notice } from "../domain/appState";
import {
	countCodePoints,
	DEFAULT_NICKNAME,
	isWithinCodePointLimit,
	MAX_NICKNAME_LENGTH,
} from "../domain/protocol";
import { ConnectionBanner } from "./ConnectionBanner";

interface TopScreenProps {
	nickname: string;
	connectionStatus: ConnectionStatus;
	notice: Notice | null;
	onNicknameChange: (value: string) => void;
	onFindPartner: () => void;
	onReconnect: () => void;
}

export function TopScreen({
	nickname,
	connectionStatus,
	notice,
	onNicknameChange,
	onFindPartner,
	onReconnect,
}: TopScreenProps) {
	const trimmedCount = countCodePoints(nickname.trim());
	const nicknameTooLong = !isWithinCodePointLimit(
		nickname,
		MAX_NICKNAME_LENGTH,
	);
	const isReady = connectionStatus === "open";
	const submitLabel = isReady
		? "相手を探す"
		: connectionStatus === "reconnecting"
			? "サーバーへ再接続中…"
			: connectionStatus === "disconnected" || connectionStatus === "closed"
				? "サーバー未接続"
				: "サーバーに接続中…";

	const handleSubmit = (event: FormEvent) => {
		event.preventDefault();
		if (!isReady || nicknameTooLong) {
			return;
		}
		onFindPartner();
	};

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

				<ConnectionBanner
					connectionStatus={connectionStatus}
					onReconnect={onReconnect}
				/>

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
						<span className="patto-field-header">
							<span className="patto-field-label">
								ニックネーム（任意・空欄OK）
							</span>
							<span
								className={`patto-char-count ${nicknameTooLong ? "patto-char-count-over" : ""}`}
							>
								{trimmedCount} / {MAX_NICKNAME_LENGTH}
							</span>
						</span>
						<input
							id="patto-nickname-input"
							type="text"
							className="patto-input"
							value={nickname}
							aria-invalid={nicknameTooLong}
							placeholder={DEFAULT_NICKNAME}
							autoComplete="off"
							onChange={(event) => onNicknameChange(event.target.value)}
						/>
						{nicknameTooLong && (
							<span className="patto-field-error" role="alert">
								ニックネームは{MAX_NICKNAME_LENGTH}文字以内で入力してください
							</span>
						)}
					</label>

					<button
						type="submit"
						className="patto-btn patto-btn-primary patto-btn-lg"
						disabled={!isReady || nicknameTooLong}
					>
						{submitLabel}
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
