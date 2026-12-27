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
