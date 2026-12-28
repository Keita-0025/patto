import type { ConnectionStatus } from "../domain/appState";

interface ConnectionBannerProps {
	connectionStatus: ConnectionStatus;
	onReconnect: () => void;
	compact?: boolean;
}

export function ConnectionBanner({
	connectionStatus,
	onReconnect,
	compact = false,
}: ConnectionBannerProps) {
	if (connectionStatus === "open" || connectionStatus === "connecting") {
		return null;
	}

	const isReconnecting = connectionStatus === "reconnecting";

	return (
		<section
			className={`patto-conn-banner ${
				isReconnecting
					? "patto-conn-banner-reconnecting"
					: "patto-conn-banner-disconnected"
			} ${compact ? "patto-conn-banner-compact" : ""}`}
			aria-label="接続ステータス"
			role="status"
			aria-live="polite"
		>
			<div className="patto-conn-banner-info">
				<span
					className={`patto-conn-dot ${
						isReconnecting
							? "patto-conn-dot-reconnecting"
							: "patto-conn-dot-disconnected"
					}`}
					aria-hidden="true"
				/>
				<span className="patto-conn-text">
					{isReconnecting
						? "サーバーへ再接続中…"
						: "サーバーとの接続が切れました"}
				</span>
			</div>
			<button
				type="button"
				className="patto-btn patto-btn-sm patto-btn-secondary patto-conn-action"
				onClick={onReconnect}
			>
				{isReconnecting ? "今すぐ再接続" : "再接続"}
			</button>
		</section>
	);
}
