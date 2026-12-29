import type { ChatEntry } from '../api/types';

// A status or tool receipt can follow the body while the request is still active.
// Only the latest assistant body after the current user message is streaming.
export function activeAssistantIndex(entries: ChatEntry[] = []): number {
  for (let index = entries.length - 1; index >= 0; index--) {
    if (entries[index].kind === 'user') return -1;
    if (entries[index].kind === 'assistant' && !entries[index].detail) return index;
  }
  return -1;
}
