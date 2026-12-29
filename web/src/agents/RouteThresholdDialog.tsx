import { useEffect, useId, useRef, useState } from 'react';
import { NativeDialog } from '../components/NativeDialog';

export function RouteThresholdDialog({ open, threshold, loadError, onClose, onSave }: {
  open: boolean;
  threshold?: number;
  loadError?: string;
  onClose: () => void;
  onSave: (threshold: number) => Promise<void>;
}) {
  const formId = useId();
  const inputId = useId();
  const hintId = useId();
  const input = useRef<HTMLInputElement>(null);
  const saving = useRef(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    if (!open || threshold === undefined) return;
    input.current?.focus();
    input.current?.select();
  }, [open, threshold]);
  const close = () => {
    if (saving.current) return;
    setError('');
    onClose();
  };

  return (
    <NativeDialog className="ag-route-threshold-dialog" open={open} title="自动选择设置" onClose={close} closeLabel="取消"
      footer={threshold !== undefined ? <button className="btn btn-primary" type="submit" form={formId} disabled={busy}>
        {busy ? '保存中…' : '保存'}
      </button> : undefined}>
      {loadError ? <p role="alert">{loadError}</p> : threshold === undefined ?
        <p role="status">正在读取追问阈值…</p> : (
        <form id={formId} noValidate onSubmit={async event => {
          event.preventDefault();
          if (saving.current || !input.current) return;
          const value = input.current.valueAsNumber;
          if (!Number.isInteger(value) || value < 0 || value > 100) {
            setError('请输入 0 到 100 之间的整数。');
            input.current.focus();
            input.current.select();
            return;
          }
          saving.current = true;
          setBusy(true);
          setError('');
          try {
            await onSave(value);
            onClose();
          } catch (problem) {
            setError(problem instanceof Error ? problem.message : '无法保存追问阈值，请重试。');
          } finally {
            saving.current = false;
            setBusy(false);
          }
        }}>
          <div className="field-group">
            <label className="field-label" htmlFor={inputId}>追问阈值</label>
            <input ref={input} id={inputId} className="text-input" type="number" min={0} max={100} step={1}
              name="threshold" required defaultValue={threshold} readOnly={busy} aria-describedby={hintId}
              aria-invalid={Boolean(error)} onChange={() => setError('')} />
            <div className="field-help" id={hintId}>判断项目的困惑度达到这个值时先问我。默认 75，改为 80 后，分数为 78 时不再因分数追问。没有分数时仍要手选收件项目。</div>
          </div>
          {error ? <p role="alert">{error}</p> : null}
        </form>
      )}
    </NativeDialog>
  );
}
