import { useEffect, useRef, useState } from 'react';
import type {
  GuardPack,
  ReplayApply,
  ReplayBaseline,
  ReplayConfirmations,
  ReplayCoverage,
  ReplayDraft,
  ReplayEdit,
  ReplayRun,
  ReplayScope,
} from './types';

export class ReplayError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
  }
}

export async function replayRequest<T>(body: object, signal?: AbortSignal): Promise<T> {
  const response = await fetch('/api/v1/guards:replay', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
    signal,
  });
  if (!response.ok) throw new ReplayError((await response.text()).trim() || 'Replay failed.', response.status);
  return response.json();
}

function transientScopeError(err: unknown) {
  return (
    err instanceof TypeError ||
    (err instanceof ReplayError && (err.status === 408 || err.status === 429 || err.status >= 500))
  );
}

export function toggleSelection(ids: string[], id: string) {
  return ids.includes(id) ? ids.filter((item) => item !== id) : [...ids, id].sort();
}

function sameEdit(a: ReplayEdit, b: ReplayEdit) {
  return a.enabled === b.enabled && (a.excluded ?? []).join(',') === (b.excluded ?? []).join(',');
}

function draftMatches(draft: ReplayDraft, reviewed: ReplayDraft) {
  return (
    draft.enabled === reviewed.enabled &&
    Object.keys(draft.edits).length === Object.keys(reviewed.edits).length &&
    Object.entries(draft.edits).every(([id, edit]) => reviewed.edits[id] && sameEdit(edit, reviewed.edits[id]))
  );
}

export function sameScope(a: ReplayScope, b: ReplayScope) {
  return (
    a.days === b.days &&
    a.before === b.before &&
    a.projects.join() === b.projects.join() &&
    a.agents.join() === b.agents.join()
  );
}

function sameCoverage(a: ReplayCoverage, b: ReplayCoverage) {
  const sameFacets = (key: 'projects' | 'agents') =>
    a[key].length === b[key].length &&
    a[key].every(({ id, label }, i) => id === b[key][i]?.id && label === b[key][i]?.label);
  return (
    a.calls === b.calls &&
    a.sessions === b.sessions &&
    a.unreadable === b.unreadable &&
    a.unplaced === b.unplaced &&
    sameFacets('projects') &&
    sameFacets('agents')
  );
}

function initialDraft(baseline: ReplayBaseline, seed: string | null): ReplayDraft {
  const pack = baseline.packs.find((p) => p.id === seed && !p.enabled && !p.readOnly);
  return pack ? { enabled: true, edits: { [pack.id]: { enabled: true } } } : { enabled: baseline.enabled, edits: {} };
}

export type ReplaySave = 'pending' | { success: boolean; message: string } | undefined;

export function useReplay(seed: string | null, setSaveNotice: (status: ReplaySave) => void) {
  const pendingSeed = useRef(seed);
  const [baseline, setBaseline] = useState<ReplayBaseline>();
  const [scopeRequest, setScopeRequest] = useState<{ scope?: ReplayScope }>({});
  const [scopeInfo, setScopeInfo] = useState<ReplayBaseline>();
  const [draft, setDraft] = useState<ReplayDraft>({ enabled: false, edits: {} });
  const [scopeError, setScopeError] = useState<{ message: string; retrying: boolean }>();
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(true);
  const [running, setRunning] = useState(false);
  const [expired, setExpired] = useState(false);
  const [conflict, setConflict] = useState(false);
  const [run, setRun] = useState<ReplayRun & { invalidated?: boolean }>();
  const [previous, setPrevious] = useState<ReplayRun | null>(null);
  const [number, setNumber] = useState(0);
  const [saving, setSaving] = useState(false);
  const submitting = useRef(false);
  const pending = useRef<AbortController | null>(null);
  useEffect(() => () => pending.current?.abort(), []);

  const scope = scopeRequest.scope ?? baseline?.scope;
  useEffect(() => {
    const controller = new AbortController();
    let poll: number | undefined;
    const pollScope = (scope: ReplayScope) => {
      poll = window.setTimeout(() => setScopeRequest({ scope }), 3000);
    };
    setLoading(true);
    setScopeError(undefined);
    replayRequest<ReplayBaseline>({ op: 'scope', ...scopeRequest }, controller.signal)
      .then((info) => {
        if (controller.signal.aborted) return;
        if (!info.revision || !info.coverage || !info.limits)
          throw new Error('Guard Replay is unavailable. Restart the local daemon.');
        if (!scopeRequest.scope) {
          setBaseline(info);
          setDraft(initialDraft(info, pendingSeed.current));
          pendingSeed.current = null;
        }
        setRun((last) =>
          last && sameScope(last.scope, info.scope) && !sameCoverage(last.coverage, info.coverage)
            ? { ...last, invalidated: true }
            : last,
        );
        setScopeInfo(info);
        if (info.preparing && !info.preparationError) pollScope(info.scope);
      })
      .catch((err) => {
        if (controller.signal.aborted) return;
        if (scopeRequest.scope && transientScopeError(err)) {
          pollScope(scopeRequest.scope);
          setScopeError({ message: 'Could not check recorded calls. Retrying…', retrying: true });
        } else {
          setScopeError({ message: err.message, retrying: false });
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => {
      controller.abort();
      window.clearTimeout(poll);
    };
  }, [scopeRequest]);

  const cancel = () => {
    if (!pending.current) return;
    pending.current.abort();
    pending.current = null;
    setRunning(false);
    setError('Replay canceled.');
  };
  const reset = () => {
    cancel();
    setSaveNotice(undefined);
    setBaseline(undefined);
    setScopeInfo(undefined);
    setScopeRequest({});
    setRun(undefined);
    setPrevious(null);
    setNumber(0);
    setConflict(false);
    setExpired(false);
    setError('');
  };
  const staleBaseline = conflict || (scopeInfo && baseline && scopeInfo.revision !== baseline.revision);
  const ready =
    !!baseline &&
    !!scope &&
    !loading &&
    !scopeError &&
    !staleBaseline &&
    !!scopeInfo &&
    !scopeInfo.preparing &&
    !scopeInfo.preparationError &&
    sameScope(scope, scopeInfo.scope);
  const stale =
    !run ||
    expired ||
    run.invalidated ||
    !ready ||
    baseline.revision !== run.revision ||
    !sameScope(scope, run.scope) ||
    !draftMatches(draft, run.review);
  const reviewReason = () => {
    if (!run || stale || running) return 'Run replay on this draft before applying it.';
    if (run.coverage.calls <= run.stats.proposed.unknown)
      return 'Choose a scope with at least one call that Replay can evaluate.';
    if (!run.review.enableMaster && !Object.keys(run.review.edits).length)
      return 'There are no configuration changes to apply.';
    return '';
  };
  const apply = async (confirmations: ReplayConfirmations, save: (request: ReplayApply) => Promise<void>) => {
    if (!run || reviewReason() || submitting.current) return;
    submitting.current = true;
    setSaving(true);
    setSaveNotice('pending');
    try {
      await save({
        replay: {
          runId: run.runId,
          revision: run.revision,
          fingerprint: run.review.fingerprint,
          enforce: true,
          confirmations,
        },
      });
      reset();
      setSaveNotice({
        success: true,
        message: `Pack changes affect the next check that reaches this daemon.${run.review.enableMaster ? ' Restart your coding agent to enable guard checks.' : ''}`,
      });
    } catch (err) {
      if (err instanceof ReplayError && err.status < 500) {
        if (err.status === 410) setExpired(true);
        else if (err.status !== 429) {
          // A backfill can invalidate a run without changing the saved configuration.
          setRun({ ...run, invalidated: true });
          setScopeRequest({ scope: run.scope });
        }
      } else {
        reset();
      }
      setSaveNotice({
        success: false,
        message:
          err instanceof Error ? err.message : 'Check Security before replaying. The save could not be confirmed.',
      });
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };
  const execute = async () => {
    if (!ready || pending.current) return;
    const controller = new AbortController();
    pending.current = controller;
    setError('');
    setSaveNotice(undefined);
    setRunning(true);
    try {
      const next = await replayRequest<ReplayRun>(
        { op: 'run', scope, revision: baseline.revision, draft },
        controller.signal,
      );
      if (controller.signal.aborted) return;
      setPrevious(run && run.inputs === next.inputs && run.revision === next.revision ? run : null);
      setRun(next);
      setScopeInfo({ ...scopeInfo, scope: next.scope, coverage: next.coverage });
      setNumber((n) => n + 1);
      setExpired(false);
    } catch (err) {
      if (controller.signal.aborted) return;
      if (err instanceof ReplayError && err.status === 409) setConflict(true);
      setError(err instanceof Error ? err.message : 'Replay failed.');
    } finally {
      if (pending.current === controller) {
        pending.current = null;
        setRunning(false);
      }
    }
  };
  const editPack = (pack: GuardPack, edit: ReplayEdit) => {
    cancel();
    const edits = { ...draft.edits };
    if (sameEdit(pack, edit)) delete edits[pack.id];
    else edits[pack.id] = edit;
    setDraft({ enabled: true, edits });
  };
  const toggleCommand = (id: string, command: string) => {
    const pack = baseline?.packs.find((p) => p.id === id);
    const commands = baseline?.commands[id];
    if (!pack || pack.readOnly || !commands) return;
    const excluded = toggleSelection((draft.edits[id] ?? pack).excluded ?? [], command);
    editPack(pack, excluded.length === commands.length ? { enabled: false } : { enabled: true, excluded });
  };
  const undo = () => {
    if (!baseline) return;
    cancel();
    setScopeRequest({ scope: baseline.scope });
    setDraft(initialDraft(baseline, null));
    setError('');
  };
  return {
    baseline,
    scope,
    scopeInfo,
    draft,
    scopeError,
    loading,
    ready,
    running,
    error,
    expired,
    stale,
    staleBaseline,
    run,
    previous,
    number,
    reviewReason: reviewReason(),
    apply,
    saving,
    execute,
    cancel,
    reset,
    undo,
    editPack,
    toggleCommand,
    expire: () => setExpired(true),
    select: (value: ReplayScope) => {
      cancel();
      setScopeRequest({ scope: value });
    },
    preview: (enabled: boolean) => {
      cancel();
      setDraft({ enabled, edits: {} });
    },
  };
}
