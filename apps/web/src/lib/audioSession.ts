export async function requestMicrophoneAudio(): Promise<MediaStream> {
	if (!navigator.mediaDevices?.getUserMedia) {
		throw new Error(
			"このブラウザでは音声通話に必要なマイク機能を利用できません。",
		);
	}
	return navigator.mediaDevices.getUserMedia({
		audio: {
			echoCancellation: true,
			noiseSuppression: true,
			autoGainControl: true,
		},
		video: false,
	});
}

export function setStreamMuted(
	stream: MediaStream | null,
	muted: boolean,
): void {
	if (!stream) {
		return;
	}
	for (const track of stream.getAudioTracks()) {
		track.enabled = !muted;
	}
}

export function stopMediaStream(stream: MediaStream | null): void {
	if (!stream) {
		return;
	}
	for (const track of stream.getTracks()) {
		track.stop();
	}
}

export function describeMediaError(err: unknown): string {
	if (err instanceof DOMException) {
		if (
			err.name === "NotAllowedError" ||
			err.name === "PermissionDeniedError"
		) {
			return "マイクの利用が許可されませんでした。チャットはそのまま続けられます。";
		}
		if (err.name === "NotFoundError" || err.name === "DevicesNotFoundError") {
			return "利用できるマイクが見つかりませんでした。チャットはそのまま続けられます。";
		}
		if (err.name === "NotReadableError") {
			return "マイクが他のアプリで使用中のため通話を開始できませんでした。";
		}
	}
	if (
		err instanceof Error &&
		err.message.includes("マイク機能を利用できません")
	) {
		return err.message;
	}
	return "音声通話の開始に失敗しました。チャットはそのまま続けられます。";
}

export interface AudioElementLike {
	srcObject: MediaProvider | null;
	play(): Promise<void> | undefined;
	pause?(): void;
}

export interface RemoteAudioSessionOptions {
	getAudioElement: () => AudioElementLike | null;
	onAutoplayBlockedChange?: (blocked: boolean) => void;
	onPlaybackError?: (error: unknown) => void;
}

export interface RemoteAudioSession {
	attachStream(stream: MediaStream | null): Promise<boolean>;
	resumePlayback(): Promise<boolean>;
	cleanup(): void;
	isAutoplayBlocked(): boolean;
}

export function isAutoplayBlockedError(err: unknown): boolean {
	if (typeof err !== "object" || err === null || !("name" in err)) {
		return false;
	}
	return (err as { name?: unknown }).name === "NotAllowedError";
}

export function createRemoteAudioSession(
	options: RemoteAudioSessionOptions,
): RemoteAudioSession {
	let playbackEpoch = 0;
	let currentStream: MediaStream | null = null;
	let autoplayBlocked = false;

	const setAutoplayBlocked = (next: boolean) => {
		if (autoplayBlocked === next) {
			return;
		}
		autoplayBlocked = next;
		options.onAutoplayBlockedChange?.(next);
	};

	const tryPlay = async (
		element: AudioElementLike,
		epoch: number,
		preserveBlockedOnOtherError: boolean,
	): Promise<boolean> => {
		try {
			await element.play();
			if (playbackEpoch !== epoch) {
				return false;
			}
			setAutoplayBlocked(false);
			return true;
		} catch (err) {
			if (playbackEpoch !== epoch) {
				return false;
			}
			if (isAutoplayBlockedError(err)) {
				setAutoplayBlocked(true);
			} else {
				if (!preserveBlockedOnOtherError) {
					setAutoplayBlocked(false);
				}
				options.onPlaybackError?.(err);
			}
			return false;
		}
	};

	const cleanup = () => {
		playbackEpoch += 1;
		currentStream = null;
		const element = options.getAudioElement();
		if (element) {
			element.pause?.();
			element.srcObject = null;
		}
		setAutoplayBlocked(false);
	};

	const attachStream = async (stream: MediaStream | null): Promise<boolean> => {
		if (!stream) {
			cleanup();
			return false;
		}
		playbackEpoch += 1;
		const epoch = playbackEpoch;
		currentStream = stream;
		const element = options.getAudioElement();
		if (!element) {
			setAutoplayBlocked(false);
			return false;
		}
		element.srcObject = stream;
		return tryPlay(element, epoch, false);
	};

	const resumePlayback = async (): Promise<boolean> => {
		const element = options.getAudioElement();
		if (!element || (!currentStream && !element.srcObject)) {
			setAutoplayBlocked(false);
			return false;
		}
		if (currentStream && element.srcObject !== currentStream) {
			element.srcObject = currentStream;
		}
		playbackEpoch += 1;
		const epoch = playbackEpoch;
		return tryPlay(element, epoch, autoplayBlocked);
	};

	return {
		attachStream,
		resumePlayback,
		cleanup,
		isAutoplayBlocked: () => autoplayBlocked,
	};
}
