import { useRef, useState } from 'react';
import type { TaskDeliveryPreviewReadOut } from '../api/types';
import { canPreviewFileName, FilePreview } from '../resources/FilePreview';
import { ResourceLinksDisabled } from '../resources/ResourceProvider';
import './deliveryReview.css';

/** The caller has checked the signed reference and frozen delivery binding. */
export function FrozenDeliveryFile({ value }: { value: TaskDeliveryPreviewReadOut }) {
  const [preview, setPreview] = useState<File>();
  const trigger = useRef<HTMLButtonElement>(null);
  const completeText = value.eof && !value.file.binary && !value.data.includes('\0');
  function open() {
    const basename = value.file.rel_path.split(/[\\/]/).pop() || 'delivery.txt';
    const digest = value.file.sha256.replace(/^sha256:/, '').replace(/[^a-zA-Z0-9_-]/g, '-').slice(0, 12);
    setPreview(new File([value.data], `独立副本-${digest}-${basename}`, { type: canPreviewFileName(basename) ? 'text/plain;charset=utf-8' : 'application/octet-stream' }));
  }
  return <div className="suite-card frozen-delivery-file" data-testid="delivery-preview-file">
    <div className="suite-card-head"><strong>{value.file.rel_path}</strong></div>
    <p className="field-help">来源：本次交付的独立副本 · 只读</p>
    <details open><summary>文件摘要与原文</summary>
      <p>SHA-256 <code>{value.file.sha256}</code></p>
      <pre className="artifact-viewer">{value.data || '（空文件）'}</pre>
    </details>
    {completeText ? <button ref={trigger} type="button" className="btn btn-sm" onClick={open}>预览与下载独立副本原文</button>
      : <p role="status">文件不是完整文本，不能生成原文下载。</p>}
    {preview && <ResourceLinksDisabled><FilePreview file={preview} textSource="verified-frozen-delivery" onClose={() => {
      setPreview(undefined);
      requestAnimationFrame(() => trigger.current?.focus({ preventScroll: true }));
    }} /></ResourceLinksDisabled>}
  </div>;
}
