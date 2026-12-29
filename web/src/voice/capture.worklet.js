class TedaVoiceCapture extends AudioWorkletProcessor {
  constructor(options) {
    super();
    this.samples = new Float32Array(Math.floor(sampleRate * options.processorOptions.seconds));
    this.length = 0;
    this.port.onmessage = () => this.finish();
  }

  finish() {
    if (!this.samples) return;
    const samples = this.samples.slice(0, this.length);
    this.samples = null;
    this.port.postMessage(samples, [samples.buffer]);
  }

  process(inputs) {
    if (!this.samples) return false;
    const channel = inputs[0]?.[0];
    if (!channel) return true;
    const count = Math.min(channel.length, this.samples.length - this.length);
    this.samples.set(channel.subarray(0, count), this.length);
    this.length += count;
    if (this.length >= this.samples.length) this.finish();
    return this.samples !== null;
  }
}

registerProcessor('teda-voice-capture', TedaVoiceCapture);
