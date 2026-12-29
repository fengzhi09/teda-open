import captureURL from './capture.worklet.js?url&no-inline';

const SAMPLE_RATE = 16_000;
const MAX_SECONDS = 30;

export function canRecordVoice(): boolean {
  return typeof navigator.mediaDevices?.getUserMedia === 'function' &&
    typeof AudioContext !== 'undefined' &&
    typeof AudioWorkletNode !== 'undefined';
}

export function encodePCM(samples: Float32Array, sourceRate: number): string {
  const frames = Math.min(SAMPLE_RATE * MAX_SECONDS, Math.floor(samples.length * SAMPLE_RATE / sourceRate));
  if (!frames) return '';
  const bytes = new Uint8Array(frames * 2);
  const pcm = new DataView(bytes.buffer);
  const stride = sourceRate / SAMPLE_RATE;
  for (let i = 0; i < frames; i += 1) {
    const from = i * stride;
    const to = (i + 1) * stride;
    let total = 0;
    for (let j = Math.floor(from); j < Math.ceil(to) && j < samples.length; j += 1) {
      const weight = Math.min(to, j + 1) - Math.max(from, j);
      total += samples[j] * weight;
    }
    const value = Math.max(-1, Math.min(1, total / stride));
    pcm.setInt16(i * 2, Math.round(value * (value < 0 ? 32768 : 32767)), true);
  }
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return btoa(binary);
}

export async function recordVoice(
  signal: AbortSignal,
  onRecording: (stop: () => void) => void,
): Promise<string> {
  signal.throwIfAborted();
  const context = new AudioContext();
  let disposed = false;
  let stream: MediaStream | undefined;
  let node: AudioWorkletNode | undefined;
  let source: MediaStreamAudioSourceNode | undefined;
  let stopTimer: number | undefined;
  let flushTimer: number | undefined;
  let abortRecording = () => {};
  const releaseTracks = () => {
    stream?.getTracks().forEach(track => track.stop());
    stream = undefined;
  };
  const aborted = new Promise<never>((_, reject) => {
    abortRecording = () => {
      releaseTracks();
      reject(signal.reason);
    };
    signal.addEventListener('abort', abortRecording, { once: true });
  });

  try {
    const permission = navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1 }, video: false })
      .then(granted => {
        if (signal.aborted || disposed) {
          granted.getTracks().forEach(track => track.stop());
          throw signal.aborted ? signal.reason : new Error('录音已结束');
        }
        stream = granted;
        return granted;
      });
    const [media] = await Promise.race([aborted, Promise.all([
      permission,
      context.audioWorklet.addModule(captureURL),
      context.resume(),
    ])]);
    signal.throwIfAborted();
    const recorder = new AudioWorkletNode(context, 'teda-voice-capture', {
      channelCount: 1,
      channelCountMode: 'explicit',
      processorOptions: { seconds: MAX_SECONDS },
    });
    node = recorder;
    source = context.createMediaStreamSource(media);

    const captured = new Promise<Float32Array>((resolve, reject) => {
      recorder.port.onmessage = ({ data }) => resolve(data as Float32Array);
      recorder.onprocessorerror = () => reject(new Error('浏览器录音处理失败。'));
      const stop = () => {
        if (flushTimer !== undefined || signal.aborted) return;
        releaseTracks();
        recorder.port.postMessage('stop');
        flushTimer = window.setTimeout(() => reject(new Error('未能收取录音数据。')), 2000);
      };
      media.getAudioTracks().forEach(track => track.addEventListener('ended', stop, { once: true, signal }));
      stopTimer = window.setTimeout(stop, MAX_SECONDS * 1000);
      onRecording(stop);
    });
    source.connect(recorder);
    recorder.connect(context.destination);
    const samples = await Promise.race([aborted, captured]);
    releaseTracks();
    return encodePCM(samples, context.sampleRate);
  } finally {
    disposed = true;
    signal.removeEventListener('abort', abortRecording);
    clearTimeout(stopTimer);
    clearTimeout(flushTimer);
    releaseTracks();
    source?.disconnect();
    node?.disconnect();
    node?.port.close();
    void context.close().catch(() => {});
  }
}
