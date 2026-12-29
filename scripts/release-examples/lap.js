'use strict';

function lap(trace) {
  let laps = 0;
  let checkpoints = 0;
  for (const { kind } of trace) {
    switch (kind) {
      case 'checkpoint-1':
        checkpoints = 1;
        break;
      case 'checkpoint-2':
        checkpoints = checkpoints === 1 ? 2 : 0;
        break;
      case 'forward':
        if (checkpoints === 2) laps += 1;
        checkpoints = 0;
        break;
      case 'reverse':
        checkpoints = 0;
        break;
    }
  }
  const elapsedMs = trace.length === 0 ? 0 : trace.at(-1).atMs - trace[0].atMs;
  return { laps, seconds: Math.floor(elapsedMs / 1000) };
}

module.exports = { lap };
