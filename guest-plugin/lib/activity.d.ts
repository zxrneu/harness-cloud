/**
 * Host activity and schedule inspection for the dsh-cloud orchestrator idle reaper and wake scheduler.
 * @module @deepseek-ai/dsh-cloud-guest/activity
 */
import type { Context } from '@deepseek-ai/cordis';
/** Breakdown of live Host activity blocking idle scale-to-zero. */
export interface CloudGuestActivityBreakdown {
    /** Agents currently executing a model or tool turn. */
    readonly runningAgents: number;
    /** Agents holding queued next-turn or next-step inbox messages. */
    readonly queuedAgents: number;
    /** Background jobs currently running or stopping. */
    readonly activeJobs: number;
    /** Interactive browser or agent terminals currently in the running state. */
    readonly runningTerminals: number;
}
/** Complete readiness, activity, and schedule wake snapshot returned to dsh-cloud. */
export interface CloudGuestStatusSnapshot {
    /** Always true once the Host plugin tree is mounted and serving probes. */
    readonly ready: true;
    /** True when stopping the Host now would interrupt active or queued work. */
    readonly activeTasks: boolean;
    /** Detailed counts behind {@link activeTasks}. */
    readonly activity: CloudGuestActivityBreakdown;
    /** Earliest RFC 3339 UTC instant of an active scheduled task, or null when none is armed. */
    readonly nextScheduledAt: string | null;
}
/**
 * Inspect live agents, background jobs, running terminals, and the earliest armed schedule.
 * Missing optional services (such as schedule or terminalController) contribute zero activity.
 * @param ctx - Host Cordis context inside the cloud guest instance.
 * @returns Snapshot consumed by the dsh-cloud idle reaper and schedule wake timer.
 */
export declare function inspectCloudGuestStatus(ctx: Context): Promise<CloudGuestStatusSnapshot>;
//# sourceMappingURL=activity.d.ts.map