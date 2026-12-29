import { useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { SvgPreview } from '../modelResponse/SvgPreview';
import { csvRows, htmlReading, PreviewTable } from './previewContent';
import type { OfficeSummary } from './officePreview';
import './filePreview.css';

type Preview = { kind: 'loading' } | { kind: 'error'; message: string } | { kind: 'text'; text: string; format: string; reading?: ReactNode[] } | { kind: 'office'; summary: OfficeSummary } | { kind: 'image' | 'audio' | 'video' | 'pdf'; url: string };
const mediaTypes: Record<string, { kind: 'image' | 'audio' | 'video'; mime: string }> = {
  png: { kind: 'image', mime: 'image/png' }, jpg: { kind: 'image', mime: 'image/jpeg' }, jpeg: { kind: 'image', mime: 'image/jpeg' }, gif: { kind: 'image', mime: 'image/gif' }, webp: { kind: 'image', mime: 'image/webp' }, avif: { kind: 'image', mime: 'image/avif' }, bmp: { kind: 'image', mime: 'image/bmp' },
  flac: { kind: 'audio', mime: 'audio/flac' }, m4v: { kind: 'video', mime: 'video/mp4' },
  mp3: { kind: 'audio', mime: 'audio/mpeg' }, wav: { kind: 'audio', mime: 'audio/wav' }, ogg: { kind: 'audio', mime: 'audio/ogg' }, m4a: { kind: 'audio', mime: 'audio/mp4' },
  mp4: { kind: 'video', mime: 'video/mp4' }, webm: { kind: 'video', mime: 'video/webm' }, mov: { kind: 'video', mime: 'video/quicktime' },
};
const textFormats = new Set('txt log json xml yaml yml csv html htm md markdown mmd mermaid svg css js ts tsx jsx py go rs sh toml ini conf'.split(' '));
export function canPreviewFileName(name: string): boolean {
  const format = name.split('.').pop()?.toLowerCase() ?? '';
  return Object.hasOwn(mediaTypes, format) || textFormats.has(format) || ['docx', 'pptx', 'xlsx', 'pdf'].includes(format);
}
function readBytes(file: Blob): Promise<ArrayBuffer> {
  if (file.arrayBuffer) return file.arrayBuffer();
  return new Promise((resolve, reject) => { const reader = new FileReader(); reader.onload = () => resolve(reader.result as ArrayBuffer); reader.onerror = () => reject(new Error('文件无法读取。')); reader.readAsArrayBuffer(file); });
}
function validPdf(bytes: Uint8Array) {
  const decoder = new TextDecoder();
  return /^%PDF-(?:1\.[0-7]|2\.0)(?:\r|\n)/.test(decoder.decode(bytes.subarray(0, 16))) && /%%EOF\s*$/.test(decoder.decode(bytes.subarray(Math.max(0, bytes.length - 1024))));
}

/** Receives a user-requested File only. No path resolution or nested resource loading. */
export function FilePreview({ file, onClose, textSource }: {
  file: File;
  onClose: () => void;
  textSource?: 'verified-frozen-delivery';
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [preview, setPreview] = useState<Preview>({ kind: 'loading' });
  const [source, setSource] = useState(false);
  const [mediaError, setMediaError] = useState(false);
  const downloads = useRef(new Set<string>());
  const format = file.name.split('.').pop()?.toLowerCase() ?? '';
  const verifiedTextFallback = textSource === 'verified-frozen-delivery' && !canPreviewFileName(file.name);
  const hasReadingMode = ['md', 'markdown', 'html', 'htm', 'csv'].includes(format);
  useEffect(() => {
    const element = dialog.current;
    if (!element) return;
    element.showModal();
    return () => { if (element.open) element.close(); };
  }, []);
  useEffect(() => {
    let cancelled = false, url = '';
    setPreview({ kind: 'loading' }); setSource(false); setMediaError(false);
    const publish = (value: Preview) => { if (!cancelled) setPreview(value); };
    async function load() {
      try {
        const media = Object.hasOwn(mediaTypes, format) ? mediaTypes[format] : undefined;
        if (media) {
          if (file.size > 64 * 1024 * 1024) throw new Error('媒体文件超过 64 MB 预览上限，请下载后打开。');
          url = URL.createObjectURL(file.slice(0, file.size, media.mime)); publish({ kind: media.kind, url }); return;
        }
        if (!verifiedTextFallback && !textFormats.has(format) && !['docx', 'pptx', 'xlsx', 'pdf'].includes(format)) throw new Error('暂不支持此格式的内容预览。可下载原文件后使用本地程序打开。');
        const limit = (verifiedTextFallback || textFormats.has(format)) ? 1024 * 1024 : 16 * 1024 * 1024;
        if (file.size > limit) throw new Error(`文件超过 ${limit / 1024 / 1024} MB 预览上限，请下载后打开。`);
        const bytes = new Uint8Array(await readBytes(file));
        if (cancelled) return;
        if (format === 'pdf') {
          if (!validPdf(bytes)) throw new Error('PDF 签名无效或文件不完整，无法在浏览器中打开。');
          url = URL.createObjectURL(new Blob([bytes], { type: 'application/pdf' })); publish({ kind: 'pdf', url }); return;
        }
        if (['docx', 'pptx', 'xlsx'].includes(format)) {
          const { readOfficePreview } = await import('./officePreview');
          publish({ kind: 'office', summary: await readOfficePreview(bytes, format) }); return;
        }
        let text: string;
        const encoding = verifiedTextFallback ? 'utf-8' : bytes[0] === 255 && bytes[1] === 254 ? 'utf-16le' : bytes[0] === 254 && bytes[1] === 255 ? 'utf-16be' : 'utf-8';
        try { text = new TextDecoder(encoding, { fatal: true }).decode(bytes); }
        catch { throw new Error('文本编码无法识别，请下载后使用本地程序打开。'); }
        if (text.includes('\0')) throw new Error('此文件包含二进制内容，不适合文本预览。');
        publish({ kind: 'text', text, format, reading: ['html', 'htm'].includes(format) ? await htmlReading(text) : undefined });
      } catch (error) { publish({ kind: 'error', message: error instanceof Error ? error.message : '预览失败，请下载原文件后打开。' }); }
    }
    void load();
    return () => { cancelled = true; if (url) URL.revokeObjectURL(url); };
  }, [file, format, verifiedTextFallback]);
  useEffect(() => () => { downloads.current.forEach(url => URL.revokeObjectURL(url)); downloads.current.clear(); }, []);
  function download() {
    const url = URL.createObjectURL(file); downloads.current.add(url);
    const link = document.createElement('a'); link.href = url; link.download = file.name; link.click();
    window.setTimeout(() => { if (downloads.current.delete(url)) URL.revokeObjectURL(url); }, 30000);
  }
  function textContent(value: Extract<Preview, { kind: 'text' }>) {
    if (source && hasReadingMode) return <pre data-file-preview-source><code>{value.text}</code></pre>;
    if (value.format === 'svg') return <SvgPreview source={value.text} />;
    if (['mmd', 'mermaid'].includes(value.format)) return <ModelResponse text={`\`\`\`\`mermaid\n${value.text}\n\`\`\`\``} />;
    if (['md', 'markdown'].includes(value.format)) return <ModelResponse text={value.text} />;
    if (value.reading) return <article className="file-preview-reading">{value.reading}</article>;
    if (value.format === 'csv') return <><p className="file-preview-note">只读表格，最多显示 200 行、40 列。</p><PreviewTable rows={csvRows(value.text)} /></>;
    return <pre data-file-preview-source><code>{value.text}</code></pre>;
  }
  return <dialog ref={dialog} data-file-preview className="file-preview" aria-label={`预览 ${file.name}`}
    onKeyDown={event => { if (event.key === 'Escape') event.stopPropagation(); }}
    onCancel={event => { event.preventDefault(); event.stopPropagation(); onClose(); }}>
    <header className="file-preview-header"><div className="file-preview-title"><h1>{file.name}</h1><p>{format.toUpperCase() || '文件'} · {file.size.toLocaleString()} 字节 · 本地预览</p></div>
      <div className="file-preview-actions"><button type="button" onClick={download}>下载原文件</button><button type="button" autoFocus onClick={onClose}>返回</button></div></header>
    {preview.kind === 'text' && hasReadingMode && <nav className="file-preview-toolbar" aria-label="文件预览操作">
      <button type="button" aria-pressed={!source} onClick={() => setSource(false)}>阅读</button><button type="button" aria-pressed={source} onClick={() => setSource(true)}>源码</button>
    </nav>}
    <div data-file-preview-content className="file-preview-content" tabIndex={0}>
      {preview.kind === 'loading' && <p role="status">正在读取文件…</p>}
      {preview.kind === 'error' && <p role="alert">{preview.message}</p>}
      {preview.kind === 'text' && textContent(preview)}
      {preview.kind === 'office' && <>{preview.summary.notes.map((note, index) => <p className="file-preview-note" key={index}>{note}</p>)}{preview.summary.sections.map((section, index) => <section key={index}><h2>{section.title}</h2>{section.paragraphs?.map((paragraph, i) => <p key={i}>{paragraph}</p>)}{section.rows && <PreviewTable rows={section.rows} rowNumbers={section.rowNumbers} />}</section>)}</>}
      {preview.kind === 'image' && <img className="file-preview-image" src={preview.url} alt={file.name} onError={() => setMediaError(true)} />}
      {preview.kind === 'audio' && <audio controls preload="metadata" src={preview.url} onError={() => setMediaError(true)} />}
      {preview.kind === 'video' && <video controls playsInline preload="metadata" src={preview.url} onError={() => setMediaError(true)} />}
      {mediaError && <p role="alert">浏览器无法解码此文件。可下载原文件后使用本地程序打开。</p>}
      {preview.kind === 'pdf' && <><h2>PDF 文件已就绪</h2><p>使用浏览器内置阅读器查看。浏览器不支持时，可下载原文件。</p><a className="file-preview-pdf" href={preview.url} target="_blank" rel="noopener noreferrer" type="application/pdf">在浏览器阅读 PDF</a></>}
    </div>
  </dialog>;
}
