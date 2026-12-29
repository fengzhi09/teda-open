import { createContext, useContext, type ReactNode } from 'react';
import '../styles/brand.css';

// 首页由启动入口决定。多工程、独立工作台和管理端并不共用端口或会话。
export const BrandHome = createContext<{ href: string; visit: number; go: () => void } | null>(null);

interface BrandLinkProps {
  className?: string;
  children?: ReactNode;
  onHome?: () => void;
  beforeHome?: () => void;
  size?: number;
  full?: boolean;
}

export function BrandLink({ className = '', children, onHome, beforeHome, size = 28, full }: BrandLinkProps) {
  const home = useContext(BrandHome);
  const go = onHome ?? home?.go;
  const file = full ? 'teda.svg' : 'teda-small.svg';
  return (
    <a className={`brand-link ${className}`} href={home?.href ?? window.location.pathname}
      title="TEDA · 返回主页" aria-label="TEDA · 返回主页"
      onClick={event => {
        if (event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        if (go) event.preventDefault();
        beforeHome?.();
        go?.();
      }}>
      <img className="brand-icon" src={`${import.meta.env.BASE_URL}assets/${file}`}
        width={size} height={size} alt="" />
      {children}
    </a>
  );
}

export function BrandMark({ size, subtitle }: { size?: number; subtitle?: string }) {
  return (
    <BrandLink className="brand-mark" size={size}>
      <span className="brand-wordmark">
        <span className="brand-title">TEDA</span>
        {subtitle ? <span className="brand-subtitle">{subtitle}</span> : null}
      </span>
    </BrandLink>
  );
}

export function BrandEmblem() {
  return <BrandLink className="brand-emblem" size={56} full />;
}
