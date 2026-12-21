import { writable } from 'svelte/store';
import type { Job } from '$lib/types';
import { api, IPForbiddenError } from '$lib/services/api';
import { instances } from './instances';
import { notifications } from './notifications';

interface JobEvent {
	type: string;
	job: Job;
}

function createJobsStore() {
	const { subscribe, set, update } = writable<Job[]>([]);
	const loading = writable(false);
	let pollInterval: ReturnType<typeof setInterval> | null = null;
	let eventSource: EventSource | null = null;
	// Track jobs observed while active so terminal transitions can be
	// announced even when the stream is down and polling takes over.
	let pollInitialized = false;
	const activeJobIds = new Set<string>();
	const handledTerminalIds = new Set<string>();

	function resetTracking() {
		pollInitialized = false;
		activeJobIds.clear();
		handledTerminalIds.clear();
	}

	function notifyTerminal(job: Job) {
		// Global toasts cover instance provisioning (create/import), which
		// has no originating page poller. Mounts, snapshots, and exports
		// are polled by their own pages.
		if (job.type !== 'create_instance' && job.type !== 'import') return;
		notifications.show(
			job.status === 'completed'
				? `Instance "${job.instance_name}" is ready`
				: `Instance "${job.instance_name}" failed: ${job.error || 'Unknown error'}`,
			job.status === 'completed' ? 'success' : 'error'
		);
	}

	function recordTerminal(job: Job, notify: boolean): boolean {
		if (handledTerminalIds.has(job.id)) return false;
		handledTerminalIds.add(job.id);
		activeJobIds.delete(job.id);
		if (notify) notifyTerminal(job);
		return true;
	}

	async function checkAndRefresh() {
		try {
			const allJobs = await api.listJobs();
			const activeJobs = allJobs.filter(
				(job) => job.status === 'pending' || job.status === 'running'
			);
			const terminalJobs = allJobs.filter(
				(job) => job.status === 'completed' || job.status === 'failed'
			);

			for (const job of activeJobs) {
				activeJobIds.add(job.id);
			}

			let shouldRefresh = false;
			for (const job of terminalJobs) {
				if (handledTerminalIds.has(job.id)) {
					activeJobIds.delete(job.id);
					continue;
				}
				const wasActive = activeJobIds.has(job.id);
				if (!pollInitialized) {
					// First poll establishes a baseline: historical terminal
					// jobs must not replay toasts, but a job observed active
					// over SSE and finished since then still deserves one.
					if (wasActive) {
						recordTerminal(job, true);
						shouldRefresh = true;
					} else {
						handledTerminalIds.add(job.id);
						activeJobIds.delete(job.id);
					}
					continue;
				}
				recordTerminal(job, true);
				shouldRefresh = true;
			}
			pollInitialized = true;

			if (shouldRefresh) {
				await instances.refresh();
			}

			set(activeJobs);
		} catch (e) {
			console.error('Failed to load jobs:', e);
		}
	}

	return {
		subscribe,
		loading: { subscribe: loading.subscribe },

		async refresh() {
			loading.set(true);
			try {
				await checkAndRefresh();
			} finally {
				loading.set(false);
			}
		},

		startPolling(intervalMs = 5000) {
			if (pollInterval) return;
			pollInterval = setInterval(checkAndRefresh, intervalMs);
		},

		stopPolling() {
			if (pollInterval) {
				clearInterval(pollInterval);
				pollInterval = null;
			}
		},

		startSSE() {
			this.stopPolling();
			resetTracking();

			if (typeof window === 'undefined') return;

			const apiUrl = import.meta.env.VITE_API_URL || '';
			const sseUrl = `${apiUrl}/api/jobs/stream`;

			try {
				eventSource = new EventSource(sseUrl);

				eventSource.onopen = () => {
					console.log('SSE connected');
				};

				eventSource.onmessage = async (event) => {
					try {
						const data: JobEvent = JSON.parse(event.data);
						if (data.job) {
							if (data.job.status === 'completed' || data.job.status === 'failed') {
								recordTerminal(data.job, true);
								update((jobs) => jobs.filter((j) => j.id !== data.job.id));
								await instances.refresh();
							} else if (data.job.status === 'running' || data.job.status === 'pending') {
								activeJobIds.add(data.job.id);
								update((jobs) => {
									const existing = jobs.find((j) => j.id === data.job.id);
									if (existing) {
										return jobs.map((j) => (j.id === data.job.id ? data.job : j));
									}
									return [...jobs, data.job];
								});
							}
						}
					} catch (e) {
						console.error('Failed to parse SSE message:', e);
					}
				};

				eventSource.onerror = () => {
					// EventSource auto-retries with backoff, which hammers a
					// denied endpoint and never surfaces the problem. Stop it,
					// probe a whitelisted endpoint (IP denial redirects to
					// /unauthorized via the API client), and otherwise keep
					// the dashboard live with polling.
					void (async () => {
						this.stopSSE();
						try {
							await api.listJobs();
						} catch (e) {
							if (e instanceof IPForbiddenError) return;
						}
						this.startPolling();
					})();
				};
			} catch (e) {
				console.error('Failed to start SSE:', e);
			}
		},

		stopSSE() {
			if (eventSource) {
				eventSource.close();
				eventSource = null;
			}
		},

		remove(jobId: string) {
			update((jobs) => jobs.filter((j) => j.id !== jobId));
		}
	};
}

export const jobs = createJobsStore();
