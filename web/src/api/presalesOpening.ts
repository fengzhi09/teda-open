import type { GoalsStartArgs, GoalsStartOut } from '../goalStart/types';
import type { UIErrorResponse, UIProblem } from './types';

export const PRESALES_OPENING_MEDIA_TYPE = 'application/x-ndjson';

export interface PresalesOpening {
  type: 'opening';
  instance_id: string;
  workspace_id: string;
  command_id: string;
  goal_id: string;
  goal_spec_revision: number;
  draft: string;
}

export interface PresalesOpeningRequest {
  args: GoalsStartArgs;
  onOpening: (opening: PresalesOpening) => void;
}

type Terminal =
  | { type: 'result'; result: GoalsStartOut }
  | { type: 'error'; error: UIErrorResponse & { error: UIProblem } };

const MAX_LINE_LENGTH = 1024 * 1024;

function invalidStream(): Error {
  return new Error('客服查证回执中断或无法核对。');
}

function parseEvent(line: string): PresalesOpening | Terminal {
  try {
    const event = JSON.parse(line) as PresalesOpening | Terminal | null;
    if (event) return event;
  } catch {
    throw invalidStream();
  }
  throw invalidStream();
}

export async function readPresalesOpening(
  body: ReadableStream<Uint8Array> | null,
  { args, onOpening }: PresalesOpeningRequest,
  checkSession: () => void,
): Promise<Terminal> {
  if (!body) throw invalidStream();
  const reader = body.getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let pending = '';
  let opening: PresalesOpening | undefined;

  try {
    while (true) {
      const { value, done } = await reader.read();
      checkSession();
      if (done) throw invalidStream();
      pending += decoder.decode(value, { stream: true });

      let end = pending.indexOf('\n');
      while (end !== -1) {
        if (end > MAX_LINE_LENGTH) throw invalidStream();
        const line = pending.slice(0, end);
        pending = pending.slice(end + 1);
        end = pending.indexOf('\n');
        if (!line.trim()) continue;
        const event = parseEvent(line);

        if (event.type === 'opening') {
          if (opening || event.instance_id !== args.expected_backend_instance_id ||
              event.workspace_id !== args.expected_workspace_id || event.command_id !== args.command_id ||
              typeof event.goal_id !== 'string' || !event.goal_id ||
              (args.goal_id && event.goal_id !== args.goal_id) ||
              !Number.isSafeInteger(event.goal_spec_revision) || event.goal_spec_revision < 1 ||
              typeof event.draft !== 'string' || !event.draft.trim()) throw invalidStream();
          opening = event;
          onOpening(event);
        } else if (event.type === 'error') {
          if (typeof event.error?.error?.code !== 'string' || typeof event.error.error.message !== 'string' ||
              (event.error.instance_id && event.error.instance_id !== args.expected_backend_instance_id)) {
            throw invalidStream();
          }
          return event;
        } else if (event.type === 'result') {
          const result = event.result;
          if (!opening || typeof result?.presales?.summary !== 'string' || !result.presales.materials ||
              result.instance_id !== opening.instance_id ||
              result.workspace?.workspace_id !== opening.workspace_id || result.command_id !== opening.command_id ||
              result.goal_id !== opening.goal_id || result.goal_spec_revision !== opening.goal_spec_revision ||
              !Number.isSafeInteger(result.goal_revision) || result.goal_revision < 1 ||
              result.suite_id !== args.suite_id || result.suite_revision !== args.suite_revision ||
              result.replayed || result.presales.sent) {
            throw invalidStream();
          }
          return event;
        } else {
          throw invalidStream();
        }
      }
      if (pending.length > MAX_LINE_LENGTH) throw invalidStream();
    }
  } finally {
    void reader.cancel().catch(() => {});
  }
}
