import { useCallback, useEffect, useRef, useState } from 'react';
import type { ConfigResponse } from './types';

export interface MemorySource {
  agent: string;
  conversation_id: string;
  generation_id?: string;
  tool_call_id: string;
  at: string;
  /** An edit replaced the text this agent retrieved. */
  earlier_version?: boolean;
}

export interface MemoryText {
  problem: string;
  fix: string;
}

export interface MemoryNote extends MemoryText {
  id: string;
  revision: number;
  status: 'pending' | 'saved';
  directory: string;
  kind: 'manual_save' | 'agent_proposal';
  source: MemorySource;
  created_at: string;
  approved_at?: string;
  auto_approved?: boolean;
  updated_at: string;
  expires_at: string;
  retrievals?: MemorySource[];
}

export interface MemoryList {
  notes: MemoryNote[];
  path: string;
  pending: number;
  saved: number;
}

export interface MemoryMatches {
  matches: MemoryNote[];
  terms: string[] | null;
  searched: number;
  directory: string;
}

async function request<T>(suffix: string, method: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const response = await fetch(`/api/v1/memories${suffix}`, {
    method,
    signal,
    redirect: 'error',
    cache: 'no-store',
    ...(body === undefined ? {} : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
  });
  if (response.status === 409) {
    if (!suffix) throw new Error('The directory changed. Cancel and reopen Save fix to review the new directory.');
    if ((await response.text()).trim() === 'memory directory changed') {
      throw new Error('The saved directory changed or is unavailable. Check the directory before approving this fix.');
    }
    throw new Error('This memory changed or expired. Refresh and review it again.');
  }
  if (response.status === 400) {
    if ((await response.text()).trim() === 'remove secrets and email addresses') {
      throw new Error('Remove secrets and email addresses and try again.');
    }
    throw new Error('Check the text and make sure the original session and directory are still available.');
  }
  if (!response.ok) throw new Error('Memory is unavailable. Check the local receiver and try again.');
  return response.json();
}

export function findMemories(directory: string, error: string, signal: AbortSignal) {
  return request<MemoryMatches>(':find', 'POST', { directory, error }, signal);
}

type Origin = Required<Pick<MemorySource, 'conversation_id' | 'generation_id' | 'tool_call_id'>>;

export function memoryScope(source: Origin, signal: AbortSignal) {
  return request<{ directory: string }>(':scope', 'POST', source, signal);
}

export function saveMemory(source: Origin & { directory: string }, text: MemoryText, signal: AbortSignal) {
  return request<MemoryNote>('', 'POST', { ...source, ...text }, signal);
}

export function changeMemory(
  note: MemoryNote,
  action: 'approve' | 'dismiss' | 'delete' | 'renew' | 'edit',
  text?: MemoryText,
) {
  const path = `/${encodeURIComponent(note.id)}`;
  const revision = note.revision;
  if (action === 'edit') return request<void>(path, 'PATCH', { revision, ...text });
  if (action === 'delete') return request<void>(path, 'DELETE', { revision });
  return request<void>(`${path}:${action}`, 'POST', { revision });
}

export function useMemories(config: ConfigResponse | null) {
  const [data, setData] = useState<MemoryList | null>(null);
  const [error, setError] = useState<string | null>(null);
  const current = useRef<AbortController | null>(null);
  const enabled = config?.labs === true && config.settings?.memory === true;
  const refresh = useCallback(() => {
    current.current?.abort();
    if (!enabled) {
      setData(null);
      setError(null);
      return;
    }
    const controller = new AbortController();
    current.current = controller;
    request<MemoryList>('', 'GET', undefined, controller.signal)
      .then((list) => {
        if (controller.signal.aborted) return;
        setData(list);
        setError(null);
      })
      .catch(() => {
        if (!controller.signal.aborted) setError('Could not load memories from the local receiver.');
      });
  }, [enabled]);
  // Refresh proposals and retrievals on the same cadence as the config poll.
  useEffect(() => {
    if (config) refresh();
    return () => current.current?.abort();
  }, [config, refresh]);
  return { enabled, data: enabled ? data : null, error, refresh };
}
