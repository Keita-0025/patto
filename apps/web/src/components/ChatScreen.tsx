import {
	type FormEvent,
	type KeyboardEvent,
	useEffect,
	useRef,
	useState,
} from "react";
import {
	type CallPhase,
	type ConnectionStatus,
	formatCallDuration,
	type Notice,
} from "../domain/appState";
import {
	type ChatMessageItem,
	countCodePoints,
	isWithinCodePointLimit,
	MAX_CHAT_MESSAGE_LENGTH,
	MAX_REPORT_REASON_LENGTH,
} from "../domain/protocol";

interface ChatScreenProps {
	connectionStatus: ConnectionStatus;
	peerNickname: string;
	peerLeft: boolean;
	messages: ChatMessageItem[];
	callPhase: CallPhase;
	callMuted: boolean;
	callElapsedSeconds: number;
	incomingFromNickname: string | null;
	notice: Notice | null;
	reportSent: boolean;
	onSendMessage: (text: string) => void;
	onRequestCall: () => void;
	onAcceptCall: () => void;
	onRejectCall: () => void;
	onEndCall: () => void;
	onToggleMute: () => void;
	onNextPartner: () => void;
	onLeaveRoom: () => void;
	onBlockPeer: () => void;
	onReportPeer: (reason: string) => void;
}

const REPORT_PRESETS = [
	"誹謗中傷・暴言",
	"スパム・勧誘",
	"不適切な発言",
] as const;

function formatSentTime(iso: string): string {
	const parsed = new Date(iso);
	if (Number.isNaN(parsed.getTime())) {
		return "";
	}
	return parsed.toLocaleTimeString("ja-JP", {
		hour: "2-digit",
		minute: "2-digit",
	});
}

export function ChatScreen({
	connectionStatus,
	peerNickname,
	peerLeft,
	messages,
	callPhase,
	callMuted,
	callElapsedSeconds,
	incomingFromNickname,
	notice,
	reportSent,
	onSendMessage,
	onRequestCall,
	onAcceptCall,
	onRejectCall,
	onEndCall,
	onToggleMute,
	onNextPartner,
	onLeaveRoom,
	onBlockPeer,
	onReportPeer,
}: ChatScreenProps) {
	const [draft, setDraft] = useState("");
	const [menuOpen, setMenuOpen] = useState(false);
	const [reportOpen, setReportOpen] = useState(false);
	const [reportReason, setReportReason] = useState("");
	const [blockConfirmOpen, setBlockConfirmOpen] = useState(false);
	const listEndRef = useRef<HTMLDivElement | null>(null);
	const menuRef = useRef<HTMLDivElement | null>(null);

	const lastMessageId = messages.at(-1)?.messageId ?? null;
	const disconnected = connectionStatus !== "open";
	const cannotSend = peerLeft || disconnected;
	const draftCount = countCodePoints(draft.trim());
	const draftTooLong = !isWithinCodePointLimit(draft, MAX_CHAT_MESSAGE_LENGTH);
	const reportCount = countCodePoints(reportReason.trim());
	const reportTooLong = !isWithinCodePointLimit(
		reportReason,
		MAX_REPORT_REASON_LENGTH,
	);

	useEffect(() => {
		if (!lastMessageId) {
			return;
		}
		listEndRef.current?.scrollIntoView({ behavior: "smooth" });
	}, [lastMessageId]);

	useEffect(() => {
		if (!menuOpen) {
			return;
		}
		const handleOutsideClick = (event: MouseEvent) => {
			if (
				menuRef.current &&
				event.target instanceof Node &&
				!menuRef.current.contains(event.target)
			) {
				setMenuOpen(false);
			}
		};
		const handleEscape = (event: globalThis.KeyboardEvent) => {
			if (event.key === "Escape") {
				setMenuOpen(false);
			}
		};
		document.addEventListener("mousedown", handleOutsideClick);
		document.addEventListener("keydown", handleEscape);
		return () => {
			document.removeEventListener("mousedown", handleOutsideClick);
			document.removeEventListener("keydown", handleEscape);
		};
	}, [menuOpen]);

	const submitMessage = () => {
		const trimmed = draft.trim();
		if (trimmed === "" || cannotSend || draftTooLong) {
			return;
		}
		onSendMessage(trimmed);
		setDraft("");
	};

	const handleFormSubmit = (event: FormEvent) => {
		event.preventDefault();
		submitMessage();
	};

	const handleInputKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>) => {
		if (
			event.key === "Enter" &&
			!event.shiftKey &&
			!event.nativeEvent.isComposing
		) {
			event.preventDefault();
			submitMessage();
		}
	};

	const handleReportSubmit = (event: FormEvent) => {
		event.preventDefault();
		const trimmed = reportReason.trim();
		if (trimmed === "" || reportTooLong) {
			return;
		}
		onReportPeer(trimmed);
		setReportOpen(false);
		setReportReason("");
	};

	const inCallBar =
		callPhase === "offering" ||
		callPhase === "connecting" ||
		callPhase === "active";

	const callButtonDisabled = cannotSend || callPhase !== "idle";

	return (
		<main className="patto-shell patto-shell-chat">
			<section className="patto-chat-frame" aria-label="1対1チャット画面">
				<header className="patto-chat-header">
					<div className="patto-peer-meta">
						<span
							className={`patto-status-dot ${cannotSend ? "patto-status-dot-off" : "patto-status-dot-on"}`}
							aria-hidden="true"
						/>
						<div className="patto-peer-text">
							<h1 className="patto-peer-name">{peerNickname}</h1>
							<span className="patto-peer-sub">
								{disconnected ? "再接続中" : peerLeft ? "退出済み" : "接続中"}
							</span>
						</div>
					</div>

					<div className="patto-header-actions">
						<button
							type="button"
							className="patto-btn patto-btn-call"
							disabled={callButtonDisabled}
							onClick={onRequestCall}
						>
							通話する
						</button>
						<button
							type="button"
							className="patto-btn patto-btn-secondary"
							disabled={disconnected}
							onClick={onNextPartner}
						>
							次へ
						</button>

						<div className="patto-menu-wrap" ref={menuRef}>
							<button
								type="button"
								className="patto-btn patto-btn-icon"
								aria-label="メニュー"
								aria-expanded={menuOpen}
								aria-haspopup="menu"
								onClick={() => setMenuOpen((prev) => !prev)}
							>
								⋯
							</button>
							{menuOpen && (
								<div className="patto-menu-dropdown" role="menu">
									<button
										type="button"
										role="menuitem"
										className="patto-menu-item"
										onClick={() => {
											setMenuOpen(false);
											onLeaveRoom();
										}}
									>
										トップへ戻る
									</button>
									<button
										type="button"
										role="menuitem"
										className="patto-menu-item"
										disabled={cannotSend || reportSent}
										onClick={() => {
											setMenuOpen(false);
											setReportOpen(true);
											setBlockConfirmOpen(false);
										}}
									>
										{reportSent ? "通報済み" : "相手を通報する"}
									</button>
									<button
										type="button"
										role="menuitem"
										className="patto-menu-item patto-menu-item-danger"
										disabled={cannotSend}
										onClick={() => {
											setMenuOpen(false);
											setBlockConfirmOpen(true);
											setReportOpen(false);
										}}
									>
										相手をブロックする
									</button>
								</div>
							)}
						</div>
					</div>
				</header>

				{inCallBar && (
					<section className="patto-call-bar" aria-label="音声通話中ステータス">
						<div className="patto-call-bar-info">
							<span className="patto-call-indicator" aria-hidden="true" />
							<span className="patto-call-label">
								{callPhase === "offering"
									? "呼び出し中…"
									: callPhase === "connecting"
										? "音声を接続中…"
										: "音声通話中"}
							</span>
							{callPhase === "active" && (
								<span className="patto-call-timer">
									{formatCallDuration(callElapsedSeconds)}
								</span>
							)}
						</div>
						<div className="patto-call-bar-actions">
							{(callPhase === "connecting" || callPhase === "active") && (
								<button
									type="button"
									className={`patto-btn patto-btn-sm ${callMuted ? "patto-btn-muted" : "patto-btn-call-ghost"}`}
									aria-pressed={callMuted}
									onClick={onToggleMute}
								>
									{callMuted ? "ミュート解除" : "ミュート"}
								</button>
							)}
							<button
								type="button"
								className="patto-btn patto-btn-sm patto-btn-danger"
								onClick={onEndCall}
							>
								通話を切る
							</button>
						</div>
					</section>
				)}

				{callPhase === "ringing" && (
					<section
						className="patto-incoming-banner"
						aria-label="通話リクエスト受信"
						role="alert"
					>
						<p className="patto-incoming-text">
							{incomingFromNickname ?? peerNickname}
							さんから音声通話のリクエストが届いています
						</p>
						<div className="patto-incoming-actions">
							<button
								type="button"
								className="patto-btn patto-btn-sm patto-btn-primary"
								onClick={onAcceptCall}
							>
								承諾
							</button>
							<button
								type="button"
								className="patto-btn patto-btn-sm patto-btn-secondary"
								onClick={onRejectCall}
							>
								あとで
							</button>
						</div>
					</section>
				)}

				{notice && (
					<div
						className={`patto-notice patto-notice-${notice.tone} patto-chat-notice`}
						role="status"
					>
						{notice.text}
					</div>
				)}

				{blockConfirmOpen && (
					<section className="patto-inline-panel" aria-label="ブロック確認">
						<p className="patto-panel-title">
							{peerNickname}さんをブロックしますか？
						</p>
						<p className="patto-panel-desc">
							ブロックするとチャットが終了し、今後この相手とはマッチしなくなります。
						</p>
						<div className="patto-panel-actions">
							<button
								type="button"
								className="patto-btn patto-btn-sm patto-btn-danger"
								onClick={() => {
									setBlockConfirmOpen(false);
									onBlockPeer();
								}}
							>
								ブロックして退出
							</button>
							<button
								type="button"
								className="patto-btn patto-btn-sm patto-btn-secondary"
								onClick={() => setBlockConfirmOpen(false)}
							>
								キャンセル
							</button>
						</div>
					</section>
				)}

				{reportOpen && (
					<form
						className="patto-inline-panel"
						aria-label="相手を通報"
						onSubmit={handleReportSubmit}
					>
						<p className="patto-panel-title">相手を通報する</p>
						<div className="patto-chip-row">
							{REPORT_PRESETS.map((preset) => (
								<button
									key={preset}
									type="button"
									className="patto-chip"
									onClick={() => setReportReason(preset)}
								>
									{preset}
								</button>
							))}
						</div>
						<textarea
							className="patto-textarea patto-report-input"
							aria-label="通報の理由"
							aria-invalid={reportTooLong}
							rows={2}
							placeholder="通報の理由を入力してください"
							value={reportReason}
							onChange={(event) => setReportReason(event.target.value)}
						/>
						<div className="patto-panel-footer">
							<span
								className={`patto-char-count ${reportTooLong ? "patto-char-count-over" : ""}`}
							>
								{reportCount} / {MAX_REPORT_REASON_LENGTH}
							</span>
							<div className="patto-panel-actions">
								<button
									type="submit"
									className="patto-btn patto-btn-sm patto-btn-danger"
									disabled={reportReason.trim() === "" || reportTooLong}
								>
									通報を送信
								</button>
								<button
									type="button"
									className="patto-btn patto-btn-sm patto-btn-secondary"
									onClick={() => {
										setReportOpen(false);
										setReportReason("");
									}}
								>
									閉じる
								</button>
							</div>
						</div>
					</form>
				)}

				<div className="patto-message-list" role="log" aria-live="polite">
					{messages.length === 0 ? (
						<p className="patto-empty-chat">
							マッチしました！まずは一言あいさつしてみましょう。
						</p>
					) : (
						messages.map((msg) => (
							<div
								key={msg.messageId}
								className={`patto-msg-row ${msg.fromSelf ? "patto-msg-row-self" : "patto-msg-row-peer"}`}
							>
								<div
									className={`patto-bubble ${msg.fromSelf ? "patto-bubble-self" : "patto-bubble-peer"}`}
								>
									{!msg.fromSelf && (
										<span className="patto-msg-sender">
											{msg.senderNickname}
										</span>
									)}
									<p className="patto-msg-text">{msg.text}</p>
								</div>
								<span className="patto-msg-time">
									{formatSentTime(msg.sentAt)}
								</span>
							</div>
						))
					)}
					<div ref={listEndRef} />
				</div>

				<form className="patto-composer" onSubmit={handleFormSubmit}>
					<div className="patto-composer-field">
						<textarea
							className="patto-composer-input"
							aria-label="メッセージ入力"
							aria-invalid={draftTooLong}
							rows={1}
							disabled={cannotSend}
							placeholder={
								disconnected
									? "再接続を待っています…"
									: peerLeft
										? "相手が退出したため送信できません"
										: "メッセージを入力（Enter で送信）"
							}
							value={draft}
							onChange={(event) => setDraft(event.target.value)}
							onKeyDown={handleInputKeyDown}
						/>
						{draftCount > 0 && (
							<span
								className={`patto-char-count patto-composer-count ${draftTooLong ? "patto-char-count-over" : ""}`}
							>
								{draftCount} / {MAX_CHAT_MESSAGE_LENGTH}
							</span>
						)}
					</div>
					<button
						type="submit"
						className="patto-btn patto-btn-primary patto-composer-send"
						disabled={cannotSend || draft.trim() === "" || draftTooLong}
					>
						送信
					</button>
				</form>
			</section>
		</main>
	);
}
