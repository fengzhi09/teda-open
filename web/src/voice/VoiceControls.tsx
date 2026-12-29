import { AudioOutlined } from '@ant-design/icons';
import type { VoiceInput } from './useVoiceInput';

export function VoiceButton({ voice }: { voice: VoiceInput }) {
  const recording = voice.state.kind === 'recording';
  return (
    <button
      type="button"
      className="agt-btn agt-voice-button"
      aria-label={recording ? '停止录音并转写' : '语音输入'}
      title={recording ? '停止录音并转写' : '语音输入'}
      onClick={recording ? voice.stop : voice.start}
      disabled={!recording && !voice.canStart}
    >
      <AudioOutlined aria-hidden="true" />
      <span>{recording ? '停止录音' : '语音输入'}</span>
    </button>
  );
}

export function VoiceStatus({ voice }: { voice: VoiceInput }) {
  const { state } = voice;
  if (state.kind === 'idle') {
    return state.notice ? <p className="agt-voice-status" role={state.error ? 'alert' : 'status'}>{state.notice}</p> : null;
  }
  if (state.kind === 'held') {
    return (
      <div className="agt-voice-status agt-voice-result">
        <details>
          <summary>待取回转写 · {state.target.label}</summary>
          <textarea readOnly value={state.text} rows={2} aria-label="保留的转写" />
        </details>
        {voice.canInsert ? <button type="button" className="agt-btn" onClick={voice.insert}>插入转写</button> : null}
        <button type="button" className="agt-btn" onClick={voice.dismiss}>关闭转写</button>
      </div>
    );
  }
  const label = state.kind === 'permission' ? '正在等待麦克风权限'
    : state.kind === 'recording' ? '录音中 · 最长 30 秒' : '正在本机转写';
  return (
    <div className="agt-voice-status">
      <span role="status">{label} · {state.label}</span>
      <button type="button" className="agt-btn" onClick={voice.cancel}>取消语音</button>
    </div>
  );
}
