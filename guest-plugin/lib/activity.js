/**
 * Host activity and schedule inspection for the dsh-cloud orchestrator idle reaper and wake scheduler.
 * @module @deepseek-ai/dsh-cloud-guest/activity
 */

async function inspectTerminalBusy(terminalController, agent, hasAgentsService, terminal) {
    if (terminal.state !== 'running')
        return false;
    const hasInspect = typeof terminalController?.inspectActivity === 'function' && typeof terminal.id === 'string' && terminal.id !== '';
    if (agent === undefined && hasAgentsService) {
        if (hasInspect) {
            try {
                const act = await terminalController.inspectActivity(undefined, terminal.id);
                return act === 'busy';
            }
            catch {
                return false;
            }
        }
        return false;
    }
    if (hasInspect && agent !== undefined) {
        try {
            const act = await terminalController.inspectActivity(agent, terminal.id);
            if (act === 'idle')
                return false;
            return true;
        }
        catch {
            return true;
        }
    }
    return true;
}

export async function inspectCloudGuestStatus(ctx) {
    const agents = ctx.get('agents');
    const jobs = ctx.get('jobs');
    const sessions = ctx.get('sessions');
    const terminalController = ctx.get('terminalController');
    const schedule = ctx.get('schedule');
    const liveAgents = agents?.list() ?? [];
    const agentById = new Map();
    let runningAgents = 0;
    let queuedAgents = 0;
    for (const agent of liveAgents) {
        agentById.set(agent.id, agent);
        if (agent.status === 'running')
            runningAgents += 1;
        if (agent.inbox.nextTurn.length > 0 || agent.inbox.nextStep.length > 0)
            queuedAgents += 1;
    }
    let activeJobs = 0;
    if (jobs !== undefined) {
        const jobOwners = [undefined, ...liveAgents.map(agent => agent.id)];
        const seenJobIds = new Set();
        for (const owner of jobOwners) {
            for (const job of jobs.list(owner)) {
                if (seenJobIds.has(job.id))
                    continue;
                seenJobIds.add(job.id);
                if (job.status === 'running' || job.status === 'stopping')
                    activeJobs += 1;
            }
        }
    }
    let runningTerminals = 0;
    let idleTerminals = 0;
    if (terminalController !== undefined) {
        const sessionIds = new Set();
        for (const agent of liveAgents)
            sessionIds.add(agent.id);
        if (sessions !== undefined) {
            for (const session of sessions.list())
                sessionIds.add(session.id);
        }
        const hasAgentsService = agents !== undefined;
        const pendingChecks = [];
        for (const sessionId of sessionIds) {
            const liveAgent = agentById.get(sessionId);
            for (const terminal of terminalController.list(sessionId)) {
                if (terminal.state !== 'running')
                    continue;
                pendingChecks.push(inspectTerminalBusy(terminalController, liveAgent, hasAgentsService, terminal));
            }
        }
        const results = await Promise.all(pendingChecks);
        for (const busy of results) {
            if (busy) {
                runningTerminals += 1;
            }
            else {
                idleTerminals += 1;
            }
        }
    }
    let nextScheduledAt = null;
    if (schedule !== undefined) {
        try {
            const result = await schedule.list({ active: true, limit: 1 });
            const earliest = result.items[0];
            if (earliest !== undefined && earliest.status === 'active') {
                nextScheduledAt = earliest.scheduledAt;
            }
        }
        catch {
            nextScheduledAt = null;
        }
    }
    const activeTasks = runningAgents > 0 || queuedAgents > 0 || activeJobs > 0 || runningTerminals > 0;
    return {
        ready: true,
        activeTasks,
        activity: {
            runningAgents,
            queuedAgents,
            activeJobs,
            runningTerminals,
            idleTerminals,
        },
        nextScheduledAt,
    };
}