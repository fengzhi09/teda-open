import { build } from 'esbuild';
import { mkdir, writeFile } from 'node:fs/promises';
import path from 'node:path';

export async function buildDesk(entry, title) {
  const output = path.resolve(process.argv[2] ?? `../dist/TEDA-${title}.html`);
  const { outputFiles } = await build({
    entryPoints: [entry], bundle: true, write: false, outdir: 'offline',
    jsx: 'automatic', define: { 'process.env.NODE_ENV': '"production"' }, minify: true, legalComments: 'inline',
  });
  function content(ext) {
    return outputFiles.find(file => file.path.endsWith(ext)).text;
  }
  const html = `<!doctype html>
  <html lang="zh-CN"><head><meta charset="UTF-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'none'; form-action 'none'; base-uri 'none'">
  <title>TEDA · ${title}</title>
  <style>body{margin:0;background:#f1f5f5}#desk{max-width:1420px;margin:auto}${content('.css')}</style>
  </head><body><main id="desk"></main>
  <script>${content('.js').replaceAll(/<\/script/gi, '<\\/script')}</script></body></html>`;
  await mkdir(path.dirname(output), { recursive: true });
  await writeFile(output, html);
}
