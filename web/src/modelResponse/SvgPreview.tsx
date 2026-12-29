import { useMemo, useState } from 'react';
import { safeDiagramImage } from './diagram';
import { DiagramPreview } from './DiagramPreview';
import './modelResponse.css';

/** Render an untrusted SVG string as an isolated, sanitized image. */
export function SvgPreview({ source }: { source: string }) {
  const result = useMemo(() => {
    try { return { image: safeDiagramImage(source), error: '' }; }
    catch { return { image: '', error: 'SVG 无法显示，请查看源码。' }; }
  }, [source]);
  const [failedImage, setFailedImage] = useState('');
  const image = result.image === failedImage ? '' : result.image;
  return <div className="model-code svg-preview" data-svg-preview>
    {image ? <DiagramPreview image={image} source={source} kind="SVG" onError={() => setFailedImage(image)} /> : <>
      <p className="model-diagram-status">{result.error || 'SVG 无法显示，请查看源码。'}</p>
      <details open><summary>图表源码</summary><pre><code>{source}</code></pre></details>
    </>}
  </div>;
}
