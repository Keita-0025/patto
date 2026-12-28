import { describe, expect, it } from "vitest";
import {
	type AudioElementLike,
	createRemoteAudioSession,
	isAutoplayBlockedError,
} from "./audioSession";

function createFakeStream(): MediaStream {
	return { id: "fake-remote-stream" } as unknown as MediaStream;
}

function createFakeAudioElement(
	playImpl: () => Promise<void>,
): AudioElementLike & { paused: boolean } {
	const element: AudioElementLike & { paused: boolean } = {
		srcObject: null,
		paused: false,
		play: () => {
			element.paused = false;
			return playImpl();
		},
		pause: () => {
			element.paused = true;
		},
	};
	return element;
}

describe("createRemoteAudioSession", () => {
	it("plays normally without triggering autoplayBlocked", async () => {
		const element = createFakeAudioElement(() => Promise.resolve());
		const blockedEvents: boolean[] = [];
		const playbackErrors: unknown[] = [];
		const stream = createFakeStream();

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
			onPlaybackError: (err) => playbackErrors.push(err),
		});

		const started = await session.attachStream(stream);

		expect(started).toBe(true);
		expect(element.srcObject).toBe(stream);
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(blockedEvents).toEqual([]);
		expect(playbackErrors).toEqual([]);
	});

	it("marks autoplayBlocked on NotAllowedError and clears it after resumePlayback succeeds", async () => {
		let shouldBlock = true;
		const element = createFakeAudioElement(() => {
			if (shouldBlock) {
				return Promise.reject(
					new DOMException(
						"Autoplay blocked by browser policy",
						"NotAllowedError",
					),
				);
			}
			return Promise.resolve();
		});
		const blockedEvents: boolean[] = [];
		const playbackErrors: unknown[] = [];
		const stream = createFakeStream();

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
			onPlaybackError: (err) => playbackErrors.push(err),
		});

		const started = await session.attachStream(stream);
		expect(started).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(true);
		expect(blockedEvents).toEqual([true]);
		expect(playbackErrors).toEqual([]);

		const stillBlocked = await session.resumePlayback();
		expect(stillBlocked).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(true);
		expect(blockedEvents).toEqual([true]);

		shouldBlock = false;
		const resumed = await session.resumePlayback();
		expect(resumed).toBe(true);
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(blockedEvents).toEqual([true, false]);
		expect(element.srcObject).toBe(stream);
	});

	it("does not mark autoplayBlocked on non-NotAllowedError failures and reports them to onPlaybackError", async () => {
		const decodeError = new DOMException("Playback aborted", "AbortError");
		const element = createFakeAudioElement(() => Promise.reject(decodeError));
		const blockedEvents: boolean[] = [];
		const playbackErrors: unknown[] = [];

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
			onPlaybackError: (err) => playbackErrors.push(err),
		});

		const started = await session.attachStream(createFakeStream());

		expect(started).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(blockedEvents).toEqual([]);
		expect(playbackErrors).toEqual([decodeError]);
	});

	it("resets autoplayBlocked, pauses playback, and clears srcObject on cleanup", async () => {
		const element = createFakeAudioElement(() =>
			Promise.reject(new DOMException("Gesture required", "NotAllowedError")),
		);
		const blockedEvents: boolean[] = [];

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
		});

		await session.attachStream(createFakeStream());
		expect(session.isAutoplayBlocked()).toBe(true);
		expect(element.srcObject).not.toBeNull();

		session.cleanup();
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(element.srcObject).toBeNull();
		expect(element.paused).toBe(true);
		expect(blockedEvents).toEqual([true, false]);

		const resumedAfterCleanup = await session.resumePlayback();
		expect(resumedAfterCleanup).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(false);
	});

	it("ignores stale play rejection when cleanup runs before play settles", async () => {
		let rejectPlay: (reason?: unknown) => void = () => {};
		const element = createFakeAudioElement(
			() =>
				new Promise<void>((_, reject) => {
					rejectPlay = reject;
				}),
		);
		const blockedEvents: boolean[] = [];

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
		});

		const attachPromise = session.attachStream(createFakeStream());
		session.cleanup();

		rejectPlay(new DOMException("Blocked", "NotAllowedError"));
		const started = await attachPromise;

		expect(started).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(element.srcObject).toBeNull();
		expect(blockedEvents).toEqual([]);
	});

	it("prevents stale play rejection from overriding a newer successful resumePlayback", async () => {
		let rejectFirst: (reason?: unknown) => void = () => {};
		let callCount = 0;
		const element = createFakeAudioElement(() => {
			callCount += 1;
			if (callCount === 1) {
				return new Promise<void>((_, reject) => {
					rejectFirst = reject;
				});
			}
			return Promise.resolve();
		});
		const blockedEvents: boolean[] = [];

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onAutoplayBlockedChange: (blocked) => blockedEvents.push(blocked),
		});

		const firstAttempt = session.attachStream(createFakeStream());
		const secondAttempt = session.resumePlayback();

		expect(await secondAttempt).toBe(true);
		rejectFirst(new DOMException("Blocked late", "NotAllowedError"));
		expect(await firstAttempt).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(false);
		expect(blockedEvents).toEqual([]);
	});

	it("keeps autoplayBlocked banner active when resumePlayback fails with a non-NotAllowedError", async () => {
		const transientError = new DOMException("Temporary failure", "AbortError");
		let attempt = 0;
		const element = createFakeAudioElement(() => {
			attempt += 1;
			if (attempt === 1) {
				return Promise.reject(
					new DOMException("Autoplay blocked", "NotAllowedError"),
				);
			}
			return Promise.reject(transientError);
		});
		const playbackErrors: unknown[] = [];

		const session = createRemoteAudioSession({
			getAudioElement: () => element,
			onPlaybackError: (err) => playbackErrors.push(err),
		});

		await session.attachStream(createFakeStream());
		expect(session.isAutoplayBlocked()).toBe(true);

		const resumed = await session.resumePlayback();
		expect(resumed).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(true);
		expect(playbackErrors).toEqual([transientError]);
	});

	it("clears autoplayBlocked when audio element is unavailable during attachStream", async () => {
		let element: (AudioElementLike & { paused: boolean }) | null =
			createFakeAudioElement(() =>
				Promise.reject(new DOMException("Blocked", "NotAllowedError")),
			);
		const session = createRemoteAudioSession({
			getAudioElement: () => element,
		});

		await session.attachStream(createFakeStream());
		expect(session.isAutoplayBlocked()).toBe(true);

		element = null;
		const attached = await session.attachStream(createFakeStream());
		expect(attached).toBe(false);
		expect(session.isAutoplayBlocked()).toBe(false);
	});

	it("recognizes NotAllowedError across DOMException and error-like objects", () => {
		expect(
			isAutoplayBlockedError(new DOMException("blocked", "NotAllowedError")),
		).toBe(true);
		expect(isAutoplayBlockedError({ name: "NotAllowedError" })).toBe(true);
		expect(
			isAutoplayBlockedError(new DOMException("aborted", "AbortError")),
		).toBe(false);
		expect(isAutoplayBlockedError(new Error("generic"))).toBe(false);
		expect(isAutoplayBlockedError(null)).toBe(false);
	});
});
