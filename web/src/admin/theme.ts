import { theme as antdTheme, type ThemeConfig } from 'antd';
import type { Theme } from '../theme/ThemeToggle';

export function adminTheme(appearance: Theme): ThemeConfig {
  // Ant Design 用计算后的颜色生成派生令牌，无法直接计算 CSS var()。
  const style = getComputedStyle(document.documentElement);
  const color = (name: string) => style.getPropertyValue(`--${name}`).trim();
  const text = color('fgColor-default');
  const muted = color('fgColor-muted');
  const canvas = color('bgColor-default');
  const panel = color('bgColor-muted');
  const focus = color('fgColor-accent');
  const hover = color('control-bgColor-hover');
  const selected = color('bgColor-accent-muted');
  const border = color('borderColor-default');

  return {
    algorithm: appearance === 'dark' ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
    token: {
      colorPrimary: color('bgColor-accent-emphasis'),
      colorInfo: focus,
      colorLink: focus,
      colorSuccess: color('fgColor-success'),
      colorWarning: color('fgColor-attention'),
      colorError: color('fgColor-danger'),
      colorInfoBg: selected,
      colorSuccessBg: color('bgColor-success-muted'),
      colorWarningBg: color('bgColor-attention-muted'),
      colorErrorBg: color('bgColor-danger-muted'),
      colorTextBase: text,
      colorText: text,
      colorTextHeading: text,
      colorTextSecondary: muted,
      colorTextTertiary: muted,
      colorTextPlaceholder: muted,
      colorBgBase: canvas,
      colorBgLayout: canvas,
      colorBgContainer: canvas,
      colorBgElevated: color('overlay-bgColor'),
      colorBgSpotlight: color('tooltip-bgColor'),
      colorBgMask: color('overlay-backdrop-bgColor'),
      colorBorder: color('borderColor-emphasis'),
      colorBorderSecondary: border,
      controlItemBgHover: hover,
      controlItemBgActive: selected,
      controlItemBgActiveHover: selected,
      controlOutline: color('borderColor-accent-muted'),
      controlOutlineWidth: 2,
      borderRadius: 6,
      controlHeight: 34,
      fontFamily: 'inherit',
    },
    components: {
      Button: {
        primaryColor: color('button-primary-fgColor-rest'),
        colorPrimary: color('button-primary-bgColor-rest'),
        colorPrimaryHover: color('button-primary-bgColor-hover'),
        colorPrimaryActive: color('button-primary-bgColor-active'),
        defaultBg: color('button-default-bgColor-rest'),
        defaultColor: text,
        defaultHoverBg: hover,
        defaultHoverColor: text,
        defaultHoverBorderColor: focus,
        defaultActiveBg: color('control-bgColor-active'),
        defaultActiveColor: text,
        defaultActiveBorderColor: focus,
      },
      Input: {
        activeBorderColor: focus,
        hoverBorderColor: focus,
      },
      Select: {
        optionSelectedBg: selected,
        optionSelectedColor: text,
      },
      Segmented: {
        trackBg: canvas,
        itemColor: muted,
        itemHoverColor: text,
        itemHoverBg: hover,
        itemSelectedBg: panel,
        itemSelectedColor: text,
        itemActiveBg: selected,
      },
    },
  };
}
