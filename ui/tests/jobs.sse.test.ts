import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { get } from 'svelte/store';
import { jobs } from '../src/lib/stores/jobs';
import { notifications } from '../src/lib/stores/notifications';
import { IPForbiddenError } from '../src/lib/services/api';
import type { Job } from '../src/lib/types/instance';

const { mockListJobs } = vi.hoisted(() => ({
	mockListJobs: vi.fn()
}));

vi.mock('$lib/services/api', async () => {
	const actual =
		await vi.importActual<typeof import('../src/lib/services/api')>('../src/lib/services/api');
	return {
		...actual,
		api: {
			listJobs: mockListJobs
		}
	};
});

class MockEventSource {
	static instances: MockEventSource[] = [];
	onopen: ((ev: Event) => void) | null = null;
	onmessage: ((ev: MessageEvent) => void) | null = null;
	onerror: (() => void) | null = null;
	close = vi.fn();
	url: string;

	constructor(url: string) {
		this.url = url;
		MockEventSource.instances.push(this);
	}

	triggerError(): void {
		this.onerror?.();
	}
}

describe('jobs SSE fallback', () => {
	beforeEach(() => {
		vi.stubGlobal('EventSource', MockEventSource);
		vi.useFakeTimers();
		MockEventSource.instances = [];
		mockListJobs.mockReset();
	});

	afterEach(() => {
		jobs.stopSSE();
		jobs.stopPolling();
		vi.useRealTimers();
		vi.unstubAllGlobals();
	});

	function latestStream(): MockEventSource {
		const stream = MockEventSource.instances[MockEventSource.instances.length - 1];
		if (!stream) throw new Error('no EventSource created');
		return stream;
	}

	it('falls back to polling when the stream fails but the backend is reachable', async () => {
		mockListJobs.mockResolvedValue([]);
		jobs.startSSE();

		latestStream().triggerError();
		await vi.advanceTimersByTimeAsync(0);
		expect(mockListJobs).toHaveBeenCalledTimes(1);

		await vi.advanceTimersByTimeAsync(5000);
		expect(mockListJobs).toHaveBeenCalledTimes(2);
	});

	it('does not poll after an IP denial (redirect already happened)', async () => {
		mockListJobs.mockRejectedValue(new IPForbiddenError('access denied'));
		jobs.startSSE();

		latestStream().triggerError();
		await vi.advanceTimersByTimeAsync(0);
		expect(mockListJobs).toHaveBeenCalledTimes(1);

		await vi.advanceTimersByTimeAsync(15000);
		expect(mockListJobs).toHaveBeenCalledTimes(1);
	});

	it('keeps polling through transient backend outages', async () => {
		mockListJobs.mockRejectedValueOnce(new Error('connection refused'));
		mockListJobs.mockResolvedValue([]);
		jobs.startSSE();

		latestStream().triggerError();
		await vi.advanceTimersByTimeAsync(0);
		expect(mockListJobs).toHaveBeenCalledTimes(1);

		await vi.advanceTimersByTimeAsync(5000);
		expect(mockListJobs).toHaveBeenCalledTimes(2);
	});

	it('notifies a failed create job when polling fallback takes over', async () => {
		const running = {
			id: 'job-fallback-fail-1',
			type: 'create_instance',
			status: 'running',
			instance_name: 'fallback-vm-1'
		} as Job;
		const failed = {
			...running,
			status: 'failed',
			error: 'multipass launch failed: qemu-img: Process operation timed out'
		} as Job;
		mockListJobs.mockResolvedValue([failed]);
		jobs.startSSE();

		const stream = latestStream();
		stream.onmessage?.({
			data: JSON.stringify({ type: 'job.updated', job: running })
		} as MessageEvent);
		await vi.advanceTimersByTimeAsync(0);

		stream.triggerError();
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(5000);

		const toast = get(notifications).find((n) => n.message.includes('fallback-vm-1'));
		expect(toast).toBeDefined();
		expect(toast?.message).toContain('qemu-img: Process operation timed out');
		expect(toast?.type).toBe('error');
		expect(get(jobs)).toEqual([]);
	});

	it('does not replay historical terminal jobs on the first fallback poll', async () => {
		const historical = {
			id: 'job-historical-1',
			type: 'create_instance',
			status: 'failed',
			instance_name: 'historical-vm-1',
			error: 'old failure'
		} as Job;
		mockListJobs.mockResolvedValue([historical]);
		jobs.startSSE();

		latestStream().triggerError();
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(5000);

		const toast = get(notifications).find((n) => n.message.includes('historical-vm-1'));
		expect(toast).toBeUndefined();
	});

	it('notifies when a polled active job transitions to terminal', async () => {
		const running = {
			id: 'job-poll-transition-1',
			type: 'create_instance',
			status: 'running',
			instance_name: 'poll-transition-vm-1'
		} as Job;
		const completed = {
			...running,
			status: 'completed'
		} as Job;
		mockListJobs
			.mockResolvedValueOnce([]) // onerror probe
			.mockResolvedValueOnce([running])
			.mockResolvedValue([completed]);
		jobs.startSSE();

		latestStream().triggerError();
		await vi.advanceTimersByTimeAsync(0);
		await vi.advanceTimersByTimeAsync(5000);
		expect(get(notifications).some((n) => n.message.includes('poll-transition-vm-1'))).toBe(false);

		await vi.advanceTimersByTimeAsync(5000);
		const toast = get(notifications).find((n) => n.message.includes('poll-transition-vm-1'));
		expect(toast).toBeDefined();
		expect(toast?.message).toContain('is ready');
		expect(toast?.type).toBe('success');
	});
});
