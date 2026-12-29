// Only callers holding a sanitized data SVG may cross this image boundary.
export async function diagramPng(image: string): Promise<Blob> {
  if (!image.startsWith('data:image/svg+xml,')) throw new Error('unsupported image');
  const img = new Image();
  await new Promise<void>((resolve, reject) => {
    const timer = window.setTimeout(() => reject(new Error('image load timeout')), 8000);
    img.onload = () => { window.clearTimeout(timer); resolve(); };
    img.onerror = () => { window.clearTimeout(timer); reject(new Error('image load failed')); };
    img.src = image;
  });
  const width = img.naturalWidth; const height = img.naturalHeight;
  if (!width || !height || Math.max(width, height) > 16000 || width * height > 16_000_000) throw new Error('image too large');
  const canvas = document.createElement('canvas');
  canvas.width = width; canvas.height = height;
  const context = canvas.getContext('2d');
  if (!context) throw new Error('canvas unavailable');
  context.drawImage(img, 0, 0);
  return new Promise((resolve, reject) => canvas.toBlob(blob => blob ? resolve(blob) : reject(new Error('PNG export failed')), 'image/png'));
}

export async function copyDiagramPng(image: string): Promise<void> {
  if (!navigator.clipboard?.write || typeof ClipboardItem === 'undefined') throw new Error('image clipboard unavailable');
  // Pass the promise immediately to retain transient user activation in Safari.
  await navigator.clipboard.write([new ClipboardItem({ 'image/png': diagramPng(image) })]);
}

export async function downloadDiagramPng(image: string): Promise<void> {
  const url = URL.createObjectURL(await diagramPng(image));
  const link = document.createElement('a');
  link.href = url; link.download = 'diagram.png'; link.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
