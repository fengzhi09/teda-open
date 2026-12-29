#!/usr/bin/env python3
"""
TEDA B11 T47 受限 Playwright 浏览器工作进程。
仅接受来自 Go 主进程的封闭 NDJSON 指令，严禁执行外部或模型传入的任意脚本。
"""

import base64
import errno
import hashlib
import inspect
import json
import os
import re
import signal
import sys
import time
from urllib.parse import urljoin, urlparse

_PLAYWRIGHT_IMPORT_ERROR = None
try:
    import playwright.sync_api as playwright_sync_api
    from playwright.sync_api import Error as PlaywrightError
    from playwright.sync_api import TimeoutError as PlaywrightTimeoutError
    from playwright.sync_api import sync_playwright
except Exception as _pw_import_exc:
    playwright_sync_api = None
    PlaywrightError = Exception
    PlaywrightTimeoutError = TimeoutError
    sync_playwright = None
    _PLAYWRIGHT_IMPORT_ERROR = _pw_import_exc

try:
    import greenlet
except ImportError:
    greenlet = None

# 静态只读控件检查函数（固定内置，绝不拼接外部脚本）。
_INSPECT_CONTROL_JS = r"""
(el, args) => {
  const allowedOrigin = (args && args.allowedOrigin) || "";
  const maxTextLen = (args && args.maxTextLen) || 1024;
  const tag = (el.tagName || "").toLowerCase();
  const rawType = (el.getAttribute && (el.getAttribute("type") || "")) || "";
  const inputType = rawType.toLowerCase();
  const role = ((el.getAttribute && el.getAttribute("role")) || "").toLowerCase();
  const id = el.id || "";
  const name = (el.getAttribute && el.getAttribute("name")) || "";
  const ariaLabel = (el.getAttribute && el.getAttribute("aria-label")) || "";
  const placeholder = (el.getAttribute && el.getAttribute("placeholder")) || "";
  const autocomplete = ((el.getAttribute && el.getAttribute("autocomplete")) || "").toLowerCase();
  const testId = (el.getAttribute && (el.getAttribute("data-control-id") || el.getAttribute("data-testid"))) || "";
  const hasDownload = !!(el.hasAttribute && el.hasAttribute("download"));
  const targetAttr = ((el.getAttribute && el.getAttribute("target")) || "").toLowerCase();

  let labelText = ariaLabel;
  if (!labelText && id) {
    try {
      const lbl = document.querySelector(`label[for="${CSS.escape(id)}"]`);
      if (lbl) labelText = (lbl.innerText || lbl.textContent || "").trim();
    } catch (_) {}
  }
  if (!labelText) {
    const parentLabel = el.closest ? el.closest("label") : null;
    if (parentLabel) labelText = (parentLabel.innerText || parentLabel.textContent || "").trim();
  }

  const rawText = (el.innerText || el.textContent || "").trim();
  const btnValue = (tag === "input" && (inputType === "button" || inputType === "submit" || inputType === "reset"))
    ? (el.value || "")
    : "";

  const sensitiveMeta = [id, name, ariaLabel, placeholder, labelText, testId, autocomplete].join(" ").toLowerCase();
  let isSensitive = false;
  let sensitiveReason = "";
  if (tag === "input" && inputType === "password") {
    isSensitive = true;
    sensitiveReason = "密码输入框";
  } else if (autocomplete === "username" || autocomplete.startsWith("cc-")) {
    isSensitive = true;
    sensitiveReason = "敏感凭据或支付自动填充字段";
  } else if (/(password|passwd|pwd|current-password|new-password|one-time-code|cc-number|cc-csc|cvv2?|cvc|credit.?card|secret|api.?key|private.?key|token|\botp\b|\bpasscode\b|\bpin\b|\biban\b|\bssn\b|access[_-]?key|session[_-]?id)/.test(sensitiveMeta)) {
    isSensitive = true;
    sensitiveReason = "敏感凭据或支付字段";
  }

  const isFile = (tag === "input" && inputType === "file");

  const inForm = !!(el.closest && el.closest("form"));
  const isSubmit = (
    (tag === "input" && inputType === "submit") ||
    (tag === "button" && inputType === "submit") ||
    (tag === "button" && inForm && inputType === "")
  );

  // 检查跨站链接或新窗口打开链接
  let href = "";
  let hrefOrigin = "";
  let isCrossOriginLink = false;
  let isPopupLink = (targetAttr === "_blank");
  const anchor = (tag === "a") ? el : (el.closest ? el.closest("a[href]") : null);
  if (anchor && anchor.getAttribute("href")) {
    const rawHref = anchor.getAttribute("href").trim();
    if (/^(javascript|vbscript|data):/i.test(rawHref)) {
      isCrossOriginLink = true;
    } else {
      try {
        const resolved = new URL(rawHref, window.location.href);
        href = resolved.href;
        hrefOrigin = resolved.origin;
        if (allowedOrigin && resolved.origin !== allowedOrigin) {
          isCrossOriginLink = true;
        }
      } catch (_) {
        isCrossOriginLink = true;
      }
    }
    if ((anchor.getAttribute("target") || "").toLowerCase() === "_blank") {
      isPopupLink = true;
    }
    if (anchor.hasAttribute("download")) {
      // 透传下载属性
    }
  }
  const anchorHasDownload = !!(anchor && anchor.hasAttribute && anchor.hasAttribute("download"));

  // 检查登录、支付、交易提交、上传等高风险交互语义
  const intentMeta = [rawText, btnValue, ariaLabel, labelText, id, name, testId].join(" ").toLowerCase();
  const blockedIntentRe = /(\blogin\b|\blog\s*in\b|\bsign\s*in\b|\bsignin\b|登录|登陆|\bpay\b|\bpayment\b|\bcheckout\b|\bpurchase\b|\bplace\s*order\b|\btransfer\b|\bsubmit\b|支付|付款|下单|结算|转账|确认交易|提交订单|提交表单|\bupload\b|上传)/i;
  const isActionEl = (tag === "button" || tag === "a" || role === "button" || role === "link" ||
    (tag === "input" && (inputType === "button" || inputType === "submit" || inputType === "file")));
  let isBlockedIntent = false;
  let blockedIntentReason = "";
  if (isActionEl && blockedIntentRe.test(intentMeta)) {
    isBlockedIntent = true;
    blockedIntentReason = "命中受限交互语义（登录/提交/交易/上传）";
  }

  const style = window.getComputedStyle(el);
  const rect = el.getBoundingClientRect();
  const visible = (
    style.display !== "none" &&
    style.visibility !== "hidden" &&
    parseFloat(style.opacity || "1") > 0 &&
    rect.width > 0 &&
    rect.height > 0
  );

  let obscured = false;
  if (visible) {
    const cx = rect.left + rect.width / 2;
    const cy = rect.top + rect.height / 2;
    const inViewport = (cx >= 0 && cy >= 0 && cx <= window.innerWidth && cy <= window.innerHeight);
    if (inViewport) {
      const hit = document.elementFromPoint(cx, cy);
      if (hit && hit !== el && !el.contains(hit) && !hit.contains(el)) {
        // 允许关联 label 覆盖
        const hitLabel = hit.closest ? hit.closest("label") : null;
        if (!(hitLabel && id && hitLabel.getAttribute("for") === id)) {
          obscured = true;
        }
      }
    }
  }

  const enabled = !el.disabled && el.getAttribute("aria-disabled") !== "true";
  const checked = !!el.checked || el.getAttribute("aria-checked") === "true";

  let safeValue = "";
  let safeText = "";
  if (!isSensitive) {
    if ("value" in el && (tag === "input" || tag === "textarea" || tag === "select")) {
      safeValue = String(el.value ?? "").slice(0, maxTextLen);
    }
    safeText = rawText.slice(0, maxTextLen);
  }

  const editable = (
    !isSensitive &&
    !isFile &&
    (
      tag === "textarea" ||
      el.isContentEditable ||
      (tag === "input" && !["hidden", "button", "submit", "reset", "checkbox", "radio", "file", "image", "password"].includes(inputType))
    )
  );

  return {
    tag,
    input_type: inputType,
    role: role || tag,
    id,
    name,
    label: (labelText || rawText || placeholder || id || name).slice(0, 128),
    control_id: testId || id || name,
    href,
    href_origin: hrefOrigin,
    in_form: inForm,
    is_sensitive: isSensitive,
    sensitive_reason: sensitiveReason,
    is_file: isFile,
    is_download: hasDownload || anchorHasDownload,
    is_submit: isSubmit,
    is_cross_origin_link: isCrossOriginLink,
    is_popup_link: isPopupLink,
    is_blocked_intent: isBlockedIntent,
    blocked_intent_reason: blockedIntentReason,
    editable,
    visible,
    enabled,
    obscured,
    checked,
    text: safeText,
    value: safeValue,
  };
}
"""

_READ_PAGE_SUMMARY_JS = r"""
(maxBytes) => {
  const title = document.title || "";
  const body = document.body ? (document.body.innerText || document.body.textContent || "") : "";
  const cleaned = body.replace(/\s+/g, " ").trim();
  const excerpt = cleaned.slice(0, maxBytes || 2048);
  let lsLen = 0;
  let ssLen = 0;
  try { lsLen = window.localStorage ? window.localStorage.length : 0; } catch (_) {}
  try { ssLen = window.sessionStorage ? window.sessionStorage.length : 0; } catch (_) {}
  return {
    title,
    excerpt,
    local_storage_len: lsLen,
    session_storage_len: ssLen,
    visibility_state: document.visibilityState || "visible",
  };
}
"""

_READ_ATTR_JS = r"""
(el, attr) => {
  const k = (attr || "").toLowerCase();
  if (k === "" || k === "text" || k === "textcontent" || k === "innertext") {
    if ("value" in el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT")) {
      return String(el.value ?? "");
    }
    return (el.innerText || el.textContent || "").trim();
  }
  if (k === "value") {
    return "value" in el ? String(el.value ?? "") : "";
  }
  if (k === "checked") {
    return el.checked ? "true" : "false";
  }
  if (k === "disabled") {
    return el.disabled ? "true" : "false";
  }
  const v = el.getAttribute ? el.getAttribute(attr) : "";
  return v == null ? "" : String(v);
}
"""


def normalize_origin(raw_url: str) -> str:
    if not raw_url:
        return ""
    u = urlparse(raw_url)
    scheme = (u.scheme or "").lower()
    if scheme not in ("http", "https"):
        return ""
    host = (u.hostname or "").lower()
    if not host:
        return ""
    port = u.port
    if (scheme == "http" and port == 80) or (scheme == "https" and port == 443):
        port = None
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    return f"{scheme}://{host}:{port}" if port else f"{scheme}://{host}"


def normalize_ws_origin(raw_url: str) -> str:
    if not raw_url:
        return ""
    u = urlparse(raw_url)
    scheme = (u.scheme or "").lower()
    if scheme == "ws":
        mapped = "http"
    elif scheme == "wss":
        mapped = "https"
    elif scheme in ("http", "https"):
        mapped = scheme
    else:
        return ""
    host = (u.hostname or "").lower()
    if not host:
        return ""
    port = u.port
    if (mapped == "http" and port == 80) or (mapped == "https" and port == 443):
        port = None
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    return f"{mapped}://{host}:{port}" if port else f"{mapped}://{host}"


def close_ws_route(ws_route, code: int = 1008, reason: str = "origin blocked"):
    """
    安全关闭 WebSocketRoute。
    Playwright Python sync_api 中 WebSocketRouteHandler.handle 直接在事件循环所在的
    dispatcher greenlet 内调用同步回调（未像 RouteHandler 那样派生子 greenlet）；
    若在回调内直接调用 sync 包装的 ws_route.close()，SyncBase._sync 会向自身
    dispatcher_fiber 忙等切换而永久死锁。当检测到当前处于 dispatcher_fiber 时，
    直接返回底层协程由 WebSocketRouteHandler.handle await 完成，确保在 _after_handle
    之前立即以指定关闭码断开页面侧连接；若运行在独立子 greenlet 则直接调用公共 close()。
    """
    impl = getattr(ws_route, "_impl_obj", None)
    dispatcher = getattr(ws_route, "_dispatcher_fiber", None)
    if (
        greenlet is not None
        and impl is not None
        and dispatcher is not None
        and greenlet.getcurrent() is dispatcher
    ):
        return impl.close(code=code, reason=reason)
    ws_route.close(code=code, reason=reason)
    return None


def _check_route_ws_callable(owner, fn, label: str) -> None:
    if owner is None or not callable(fn):
        raise WorkerError(
            "route_web_socket_unavailable",
            f"{label} 缺少可用的 route_web_socket 钩子，拒绝启动无 WebSocket 拦截的浏览器驱动",
            pre_action=True,
        )
    try:
        sig = inspect.signature(fn)
        if isinstance(owner, type):
            try:
                sig.bind(object(), "**/*", lambda _ws: None)
            except TypeError:
                sig.bind("**/*", lambda _ws: None)
        else:
            sig.bind("**/*", lambda _ws: None)
    except ValueError:
        pass
    except TypeError as exc:
        raise WorkerError(
            "route_web_socket_unavailable",
            f"{label}.route_web_socket 签名不兼容: {exc}",
            pre_action=True,
        ) from exc


def verify_route_web_socket_api() -> None:
    bc_cls = getattr(playwright_sync_api, "BrowserContext", None)
    _check_route_ws_callable(bc_cls, getattr(bc_cls, "route_web_socket", None), "BrowserContext")
    try:
        import playwright._impl._browser_context as impl_bc_mod
    except ImportError:
        impl_bc_mod = None
    if impl_bc_mod is not None:
        impl_bc_cls = getattr(impl_bc_mod, "BrowserContext", None)
        if impl_bc_cls is not None:
            _check_route_ws_callable(
                impl_bc_cls,
                getattr(impl_bc_cls, "route_web_socket", None),
                "底层 BrowserContext",
            )
    ws_route_cls = getattr(playwright_sync_api, "WebSocketRoute", None)
    if ws_route_cls is not None:
        if not callable(getattr(ws_route_cls, "close", None)) or not callable(
            getattr(ws_route_cls, "connect_to_server", None)
        ):
            raise WorkerError(
                "route_web_socket_unavailable",
                "Playwright WebSocketRoute 缺少 close/connect_to_server 方法，驱动不可用",
                pre_action=True,
            )


def sha256_hex(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8", errors="replace")).hexdigest()


def css_escape_attr_value(val: str) -> str:
    return val.replace("\\", "\\\\").replace('"', '\\"')


def selector_candidates(control: dict) -> list:
    loc = (control.get("locator") or "").strip()
    if loc:
        return [loc]
    cid = (control.get("control_id") or "").strip()
    if not cid:
        return []
    esc = css_escape_attr_value(cid)
    return [
        f'[data-control-id="{esc}"]',
        f'[data-testid="{esc}"]',
        f'[id="{esc}"]',
        f'[name="{esc}"]',
    ]


def build_selector(control: dict) -> str:
    cands = selector_candidates(control)
    return ", ".join(cands) if cands else ""


class ContextState:
    def __init__(self, context_id: str, allowed_origin: str, epoch: int, context, page):
        self.context_id = context_id
        self.allowed_origin = allowed_origin
        self.epoch = epoch
        self.nav_seq = 0
        self.context = context
        self.page = page
        self.blocked_requests = 0
        self.blocked_nav_requests = 0
        self.blocked_popups = 0
        self.blocked_dialogs = 0
        self.blocked_downloads = 0
        self.blocked_filechoosers = 0
        self.blocked_submits = 0
        self.blocked_origins = []
        self.last_block_reason = ""
        self.initial_storage_clean = True

    def stats_dict(self) -> dict:
        return {
            "epoch": self.epoch,
            "blocked_requests": self.blocked_requests,
            "blocked_popups": self.blocked_popups,
            "blocked_dialogs": self.blocked_dialogs,
            "blocked_downloads": self.blocked_downloads,
            "blocked_filechoosers": self.blocked_filechoosers,
            "blocked_submits": self.blocked_submits,
            "blocked_origins": list(self.blocked_origins),
            "last_block_reason": self.last_block_reason,
        }

    def record_blocked_origin(self, origin_label: str, reason: str, is_nav: bool):
        self.blocked_requests += 1
        if is_nav:
            self.blocked_nav_requests += 1
        self.last_block_reason = reason
        if origin_label and origin_label not in self.blocked_origins and len(self.blocked_origins) < 20:
            self.blocked_origins.append(origin_label)

    def revision(self) -> str:
        return f"e{self.epoch}:n{self.nav_seq}"


def _is_chromium_missing_error(exc: Exception) -> bool:
    if isinstance(exc, FileNotFoundError):
        return True
    if isinstance(exc, OSError) and getattr(exc, "errno", None) == errno.ENOENT:
        return True
    msg = str(exc).lower()
    if "executable doesn't exist" in msg or "executable does not exist" in msg:
        return True
    if "please run the following command to download new browsers" in msg:
        return True
    if ("chromium" in msg or "chrome" in msg) and (
        "no such file" in msg
        or "not found" in msg
        or "does not exist" in msg
        or "doesn't exist" in msg
    ):
        return True
    return False


def _is_transient_transport_error(exc: Exception) -> bool:
    if isinstance(exc, (NotImplementedError, AttributeError, TypeError)):
        return False
    if isinstance(exc, (PlaywrightTimeoutError, TimeoutError, BrokenPipeError, ConnectionError, EOFError)):
        return True
    msg = str(exc).lower()
    if any(
        marker in msg
        for marker in (
            "route_web_socket",
            "routewebsocket",
            "not supported",
            "unsupported",
            "unimplemented",
            "not implemented",
            "unknown method",
        )
    ):
        return False
    return any(
        marker in msg
        for marker in (
            "target page, context or browser has been closed",
            "browser has been closed",
            "context has been closed",
            "connection closed",
            "target closed",
            "browser closed",
            "pipe closed",
            "broken pipe",
            "epipe",
        )
    )


class BrowserWorker:
    def __init__(self, headless: bool, viewport_width: int, viewport_height: int):
        self.headless = headless
        self.viewport_width = viewport_width
        self.viewport_height = viewport_height
        self.pw = None
        self.browser = None
        self.contexts = {}
        self.epoch_counter = 0

    def _verify_context_route_web_socket(self, ctx) -> None:
        ws_hook = getattr(ctx, "route_web_socket", None)
        _check_route_ws_callable(ctx, ws_hook, "BrowserContext 实例")
        try:
            ws_hook("**/*", lambda _ws: None)
        except WorkerError:
            raise
        except Exception as exc:
            if _is_transient_transport_error(exc):
                raise WorkerError(
                    "driver_startup_failed",
                    f"校验 BrowserContext.route_web_socket 时浏览器连接异常中断: {exc}",
                    pre_action=True,
                ) from exc
            raise WorkerError(
                "route_web_socket_unavailable",
                f"BrowserContext.route_web_socket 功能验证失败，驱动不可用: {exc}",
                pre_action=True,
            ) from exc

    def start(self) -> dict:
        if _PLAYWRIGHT_IMPORT_ERROR is not None or playwright_sync_api is None or not callable(sync_playwright):
            raise WorkerError(
                "driver_startup_failed",
                f"导入 Playwright 运行时失败: {_PLAYWRIGHT_IMPORT_ERROR or 'sync_playwright 不可用'}",
                pre_action=True,
            )
        verify_route_web_socket_api()
        try:
            self.pw = sync_playwright().start()
        except Exception as exc:
            if _is_chromium_missing_error(exc):
                raise WorkerError(
                    "chromium_missing",
                    f"Chromium 可执行文件缺失或不可用: {exc}",
                    pre_action=True,
                ) from exc
            raise WorkerError(
                "driver_startup_failed",
                f"启动 Playwright 运行时失败: {exc}",
                pre_action=True,
            ) from exc
        try:
            exe = getattr(self.pw.chromium, "executable_path", "") or ""
            if not exe or not os.path.isfile(exe):
                raise WorkerError(
                    "chromium_missing",
                    f"未找到 Chromium 可执行文件: {exe or '<empty>'}",
                    pre_action=True,
                )
            try:
                self.browser = self.pw.chromium.launch(
                    headless=self.headless,
                    args=[
                        "--disable-extensions",
                        "--disable-background-networking",
                        "--disable-sync",
                        "--no-first-run",
                        "--no-default-browser-check",
                        "--disable-component-update",
                        "--disable-default-apps",
                        "--disable-popup-blocking",
                    ],
                )
            except Exception as exc:
                if _is_chromium_missing_error(exc):
                    raise WorkerError(
                        "chromium_missing",
                        f"Chromium 可执行文件缺失或不可执行: {exc}",
                        pre_action=True,
                    ) from exc
                raise WorkerError(
                    "driver_startup_failed",
                    f"Chromium 启动失败: {exc}",
                    pre_action=True,
                ) from exc
            probe_ctx = None
            try:
                try:
                    probe_ctx = self.browser.new_context(
                        viewport={"width": self.viewport_width, "height": self.viewport_height},
                        accept_downloads=False,
                        ignore_https_errors=False,
                        service_workers="block",
                        permissions=[],
                    )
                except Exception as exc:
                    raise WorkerError(
                        "driver_startup_failed",
                        f"创建浏览器探测上下文失败: {exc}",
                        pre_action=True,
                    ) from exc
                self._verify_context_route_web_socket(probe_ctx)
                browser_pid = self._browser_pid() if os.name == "posix" else 0
            finally:
                if probe_ctx is not None:
                    try:
                        probe_ctx.close()
                    except Exception:
                        pass
        except Exception:
            self.close()
            raise
        pw_ver = ""
        try:
            import playwright as pw_pkg
            pw_ver = getattr(pw_pkg, "__version__", "") or ""
        except Exception:
            pw_ver = ""
        if not pw_ver:
            try:
                import importlib.metadata as md
                pw_ver = md.version("playwright")
            except Exception:
                pw_ver = ""
        return {
            "ready": True,
            "pid": os.getpid(),
            "playwright_version": pw_ver,
            "chromium_version": self.browser.version,
            "browser_pid": browser_pid,
            "route_web_socket_supported": True,
        }

    def _browser_pid(self) -> int:
        # 只观察本次启动的浏览器。若驱动也崩溃，宿主仍可独立检查其退出。
        session = self.browser.new_browser_cdp_session()
        try:
            processes = session.send("SystemInfo.getProcessInfo")["processInfo"]
            pid = next((p.get("id") for p in processes if p.get("type") == "browser"), None)
            if type(pid) is not int or pid <= 0:
                raise WorkerError("driver_startup_failed", "无法确认 Chromium 进程标识", pre_action=True)
            return pid
        finally:
            session.detach()

    def close(self):
        for cid in list(self.contexts.keys()):
            st = self.contexts.pop(cid, None)
            if st is not None:
                try:
                    st.context.close()
                except Exception:
                    pass
        if self.browser is not None:
            try:
                self.browser.close()
            except Exception:
                pass
            self.browser = None
        if self.pw is not None:
            try:
                self.pw.stop()
            except Exception:
                pass
            self.pw = None

    def _create_context(self, context_id: str, allowed_origin: str) -> ContextState:
        self.epoch_counter += 1
        ctx = self.browser.new_context(
            viewport={"width": self.viewport_width, "height": self.viewport_height},
            accept_downloads=False,
            ignore_https_errors=False,
            service_workers="block",
            permissions=[],
        )
        state = ContextState(context_id, allowed_origin, self.epoch_counter, ctx, None)

        def on_route(route):
            req = route.request
            req_url = req.url or ""
            if req_url == "about:blank":
                route.continue_()
                return
            parsed_req = urlparse(req_url)
            req_origin = normalize_origin(req_url)
            is_main_nav = False
            try:
                is_main_nav = req.is_navigation_request() and (state.page is not None and req.frame == state.page.main_frame)
            except Exception:
                is_main_nav = req.is_navigation_request()
            if parsed_req.username or parsed_req.password:
                state.record_blocked_origin(
                    req_origin or "userinfo://blocked",
                    "拦截携带认证凭据的 URL 请求",
                    is_main_nav,
                )
                try:
                    route.abort("blockedbyclient")
                except Exception:
                    pass
                return
            if not req_origin or req_origin != state.allowed_origin:
                label = req_origin or (parsed_req.scheme + "://blocked")
                state.record_blocked_origin(
                    label,
                    f"拦截未授权跨来源请求: {label}（仅允许 {state.allowed_origin}）",
                    is_main_nav,
                )
                try:
                    route.abort("blockedbyclient")
                except Exception:
                    pass
                return
            if req.is_navigation_request() and (req.method or "GET").upper() not in ("GET", "HEAD"):
                state.blocked_submits += 1
                state.last_block_reason = f"拦截未授权表单提交导航({(req.method or 'POST').upper()})"
                try:
                    route.abort("blockedbyclient")
                except Exception:
                    pass
                return
            try:
                resp = route.fetch(max_redirects=0)
            except Exception:
                try:
                    route.abort("failed")
                except Exception:
                    pass
                return
            status = resp.status
            headers = resp.headers or {}
            if 300 <= status < 400:
                loc = headers.get("location") or headers.get("Location") or ""
                if loc:
                    dest_url = urljoin(req_url, loc)
                    dest_origin = normalize_origin(dest_url)
                    if not dest_origin or dest_origin != state.allowed_origin:
                        label = dest_origin or (urlparse(dest_url).scheme + "://blocked")
                        state.record_blocked_origin(
                            label,
                            f"拦截未授权跨来源重定向({status}): {label}（仅允许 {state.allowed_origin}）",
                            is_main_nav,
                        )
                        try:
                            route.abort("blockedbyclient")
                        except Exception:
                            pass
                        return
            disp = (headers.get("content-disposition") or headers.get("Content-Disposition") or "").lower()
            if "attachment" in disp:
                state.blocked_downloads += 1
                state.last_block_reason = "拦截未授权文件下载响应(Content-Disposition: attachment)"
                try:
                    route.abort("blockedbyclient")
                except Exception:
                    pass
                return
            try:
                route.fulfill(response=resp)
            except Exception:
                pass

        ctx.route("**/*", on_route)

        ws_hook = getattr(ctx, "route_web_socket", None)
        try:
            _check_route_ws_callable(ctx, ws_hook, "BrowserContext 实例")
        except WorkerError:
            try:
                ctx.close()
            except Exception:
                pass
            raise

        def on_ws(ws_route):
            ws_url = ws_route.url or ""
            parsed_ws = urlparse(ws_url)
            ws_origin = normalize_ws_origin(ws_url)
            if parsed_ws.username or parsed_ws.password:
                state.record_blocked_origin(
                    ws_origin or "userinfo://blocked",
                    "拦截携带认证凭据的 WebSocket 请求",
                    False,
                )
                try:
                    return close_ws_route(ws_route, code=1008, reason="credentials blocked")
                except Exception:
                    return None
            if not ws_origin or ws_origin != state.allowed_origin:
                label = ws_origin or (parsed_ws.scheme + "://blocked")
                state.record_blocked_origin(
                    label,
                    f"拦截未授权跨来源 WebSocket: {label}（仅允许 {state.allowed_origin}）",
                    False,
                )
                try:
                    return close_ws_route(ws_route, code=1008, reason="origin blocked")
                except Exception:
                    return None
            try:
                ws_route.connect_to_server()
            except Exception:
                try:
                    return close_ws_route(ws_route, code=1011, reason="upstream failed")
                except Exception:
                    return None
            return None

        try:
            ws_hook("**/*", on_ws)
        except WorkerError:
            try:
                ctx.close()
            except Exception:
                pass
            raise
        except Exception as exc:
            try:
                ctx.close()
            except Exception:
                pass
            if _is_transient_transport_error(exc):
                raise WorkerError(
                    "driver_unavailable",
                    f"注册 BrowserContext.route_web_socket 时浏览器连接异常中断: {exc}",
                    pre_action=True,
                ) from exc
            raise WorkerError(
                "route_web_socket_unavailable",
                f"注册 BrowserContext.route_web_socket 拦截钩子失败，驱动不可用: {exc}",
                pre_action=True,
            ) from exc

        page = ctx.new_page()
        state.page = page

        def on_new_page(new_page):
            if new_page != state.page:
                state.blocked_popups += 1
                state.last_block_reason = "拦截未授权弹窗或新标签页"
                try:
                    new_page.close()
                except Exception:
                    pass

        ctx.on("page", on_new_page)

        def on_dialog(dialog):
            state.blocked_dialogs += 1
            state.last_block_reason = f"拦截页面交互弹窗({dialog.type})"
            try:
                dialog.dismiss()
            except Exception:
                pass

        page.on("dialog", on_dialog)

        def on_download(download):
            state.blocked_downloads += 1
            state.last_block_reason = "拦截未授权文件下载"
            try:
                download.cancel()
            except Exception:
                pass

        page.on("download", on_download)

        def on_filechooser(_fc):
            state.blocked_filechoosers += 1
            state.last_block_reason = "拦截未授权文件上传选择器"

        page.on("filechooser", on_filechooser)

        def on_frame_navigated(frame):
            if frame == state.page.main_frame:
                state.nav_seq += 1

        page.on("framenavigated", on_frame_navigated)

        try:
            cookies = ctx.cookies()
            state.initial_storage_clean = (len(cookies) == 0)
        except Exception:
            state.initial_storage_clean = True

        self.contexts[context_id] = state
        return state

    def _get_or_create_context(self, context_id: str, allowed_origin: str, create_if_missing: bool):
        st = self.contexts.get(context_id)
        if st is not None:
            if st.allowed_origin != allowed_origin:
                raise WorkerError(
                    "target_out_of_scope",
                    f"上下文 {context_id} 已绑定来源 {st.allowed_origin}，拒绝切换到 {allowed_origin}",
                    pre_action=True,
                    policy_block=True,
                )
            return st, False
        if not create_if_missing:
            raise WorkerError("context_drifted", f"目标上下文 {context_id} 不存在或已关闭，原观察引用失效", pre_action=True)
        return self._create_context(context_id, allowed_origin), True

    def _discard_context(self, context_id: str):
        st = self.contexts.pop(context_id, None)
        if st is not None:
            try:
                st.context.close()
            except Exception:
                pass

    def _discard_created_context_on_error(self, context_id: str, state: ContextState, exc: Exception):
        snap_stats = state.stats_dict()
        self._discard_context(context_id)
        if isinstance(exc, WorkerError):
            if exc.stats is None:
                exc.stats = snap_stats
            exc.context_discarded = True

    def _safe_goto(self, state: ContextState, target_url: str, timeout_ms: int):
        origin = normalize_origin(target_url)
        if origin != state.allowed_origin:
            raise WorkerError(
                "target_out_of_scope",
                f"拒绝跨来源导航到 {origin or target_url}（允许 {state.allowed_origin}）",
                pre_action=True,
                policy_block=True,
            )
        base_requests = state.blocked_requests
        base_nav_blocked = state.blocked_nav_requests
        base_downloads = state.blocked_downloads
        base_submits = state.blocked_submits
        try:
            state.page.goto(target_url, wait_until="domcontentloaded", timeout=timeout_ms)
        except PlaywrightTimeoutError as exc:
            raise WorkerError("timeout", f"页面加载超时: {exc}")
        except PlaywrightError as exc:
            msg = str(exc)
            if (
                "interrupted by another navigation" in msg
                and ("chrome-error://chromewebdata/" in msg or target_url in msg)
                and state.blocked_nav_requests == base_nav_blocked
                and state.blocked_downloads == base_downloads
                and state.blocked_submits == base_submits
            ):
                # 前一次被拦截导航的错误页或回退刚落定，等待片刻后重试一次本次已授权的同源导航
                try:
                    state.page.wait_for_timeout(80)
                    state.page.goto(target_url, wait_until="domcontentloaded", timeout=timeout_ms)
                except PlaywrightTimeoutError as exc2:
                    raise WorkerError("timeout", f"页面加载超时: {exc2}")
                except PlaywrightError as exc2:
                    msg = str(exc2)
                    if state.blocked_downloads > base_downloads or "Download is starting" in msg:
                        try:
                            state.page.wait_for_timeout(100)
                        except Exception:
                            pass
                        if state.blocked_downloads == base_downloads:
                            state.blocked_downloads += 1
                        raise WorkerError("download_blocked", state.last_block_reason or "目标链接触发未授权文件下载，已拦截")
                    if state.blocked_submits > base_submits:
                        try:
                            state.page.wait_for_timeout(100)
                        except Exception:
                            pass
                        raise WorkerError("blocked_submit", state.last_block_reason or "目标导航触发未授权表单提交，已拦截")
                    if state.blocked_nav_requests > base_nav_blocked or "ERR_BLOCKED_BY_CLIENT" in msg:
                        try:
                            state.page.wait_for_timeout(100)
                        except Exception:
                            pass
                        if state.blocked_nav_requests == base_nav_blocked and state.blocked_requests == base_requests:
                            state.record_blocked_origin(origin or "blocked", state.last_block_reason or "跨站重定向或未授权来源被拦截", True)
                        raise WorkerError("target_out_of_scope", state.last_block_reason or "跨站重定向或未授权来源被拦截")
                    raise WorkerError("navigation_failed", f"页面加载失败: {msg}")
            elif state.blocked_downloads > base_downloads or "Download is starting" in msg:
                try:
                    state.page.wait_for_timeout(100)
                except Exception:
                    pass
                if state.blocked_downloads == base_downloads:
                    state.blocked_downloads += 1
                raise WorkerError("download_blocked", state.last_block_reason or "目标链接触发未授权文件下载，已拦截")
            elif state.blocked_submits > base_submits:
                try:
                    state.page.wait_for_timeout(100)
                except Exception:
                    pass
                raise WorkerError("blocked_submit", state.last_block_reason or "目标导航触发未授权表单提交，已拦截")
            elif state.blocked_nav_requests > base_nav_blocked or "ERR_BLOCKED_BY_CLIENT" in msg:
                # 等待被中止导航的错误页落定，避免干扰后续同源导航
                try:
                    state.page.wait_for_timeout(100)
                except Exception:
                    pass
                if state.blocked_nav_requests == base_nav_blocked and state.blocked_requests == base_requests:
                    state.record_blocked_origin(origin or "blocked", state.last_block_reason or "跨站重定向或未授权来源被拦截", True)
                raise WorkerError("target_out_of_scope", state.last_block_reason or "跨站重定向或未授权来源被拦截")
            else:
                raise WorkerError("navigation_failed", f"页面加载失败: {msg}")

        # 导航结束后复核最终 URL 来源及延时拦截事件（如 meta refresh 立即跨站跳转）
        try:
            state.page.wait_for_timeout(60)
        except Exception:
            pass
        if state.blocked_downloads > base_downloads:
            raise WorkerError("download_blocked", state.last_block_reason or "目标页面触发未授权文件下载，已拦截")
        if state.blocked_submits > base_submits:
            raise WorkerError("blocked_submit", state.last_block_reason or "目标页面触发未授权表单提交，已拦截")
        if state.blocked_nav_requests > base_nav_blocked:
            raise WorkerError("target_out_of_scope", state.last_block_reason or "跨站重定向被拦截")
        cur_url = state.page.url or ""
        cur_origin = normalize_origin(cur_url)
        if cur_url != "about:blank" and cur_origin != state.allowed_origin:
            raise WorkerError(
                "target_out_of_scope",
                f"页面最终来源 {cur_origin or cur_url} 超出授权范围 {state.allowed_origin}",
                policy_block=True,
            )

    def _inspect_control(self, state: ContextState, control: dict, timeout_ms: int, scroll_into_view: bool, require_unique: bool = False):
        cands = selector_candidates(control)
        if not cands:
            return None, None, 0, ""
        chosen_sel = cands[0]
        chosen_loc = None
        chosen_count = 0
        for sel in cands:
            try:
                loc = state.page.locator(sel)
                cnt = loc.count()
            except PlaywrightError as exc:
                raise WorkerError("invalid_input", f"无效控件定位器: {exc}", pre_action=True)
            if cnt > 0:
                chosen_sel = sel
                chosen_loc = loc
                chosen_count = cnt
                break
        if chosen_count == 0 or chosen_loc is None:
            return None, None, 0, chosen_sel
        if require_unique and chosen_count > 1:
            raise WorkerError("invalid_input", f"控件定位器不唯一（命中 {chosen_count} 个元素），拒绝执行交互", pre_action=True)
        locator = chosen_loc.first
        if scroll_into_view:
            try:
                locator.scroll_into_view_if_needed(timeout=min(timeout_ms, 5000))
            except Exception:
                pass
        try:
            meta = locator.evaluate(
                _INSPECT_CONTROL_JS,
                {"allowedOrigin": state.allowed_origin, "maxTextLen": 2048},
                timeout=min(timeout_ms, 5000),
            )
            return locator, meta, chosen_count, chosen_sel
        except PlaywrightError:
            return locator, None, chosen_count, chosen_sel

    def _check_observation_ref(self, state: ContextState, expected_obs: dict):
        if not expected_obs:
            return
        exp_rev = (expected_obs.get("revision") or "").strip()
        if exp_rev and exp_rev != state.revision():
            raise WorkerError("context_drifted", f"页面观察修订已漂移（预期 {exp_rev}，当前 {state.revision()}）", pre_action=True)

    def _snapshot(self, state: ContextState, control: dict, max_bytes: int, timeout_ms: int, scroll: bool = False) -> dict:
        cur_url = state.page.url or ""
        cur_origin = normalize_origin(cur_url)
        target_matched = (cur_url != "" and cur_url != "about:blank" and cur_origin == state.allowed_origin)
        drift_reason = ""
        if cur_url == "" or cur_url == "about:blank":
            drift_reason = "目标页面尚未加载"
        elif cur_origin != state.allowed_origin:
            drift_reason = f"当前站点来源 {cur_origin or cur_url} 与授权来源 {state.allowed_origin} 不一致"

        page_meta = {"title": "", "excerpt": "", "local_storage_len": 0, "session_storage_len": 0, "visibility_state": "visible"}
        try:
            page_meta = state.page.evaluate(_READ_PAGE_SUMMARY_JS, max_bytes)
        except Exception:
            pass

        digest_src = f"{cur_url}\n{page_meta.get('title', '')}\n{page_meta.get('excerpt', '')}"
        digest = sha256_hex(digest_src)

        control_matched = True
        obscured = False
        control_sensitive = False
        control_info = None
        if control and (control.get("control_id") or control.get("locator")):
            _, meta, match_count, resolved_sel = self._inspect_control(state, control, timeout_ms, scroll_into_view=scroll)
            if meta is None:
                control_matched = False
                if not drift_reason:
                    drift_reason = "未定位到指定控件"
            elif match_count > 1:
                control_matched = False
                if not drift_reason:
                    drift_reason = f"控件定位器不唯一（命中 {match_count} 个元素）"
            else:
                control_matched = bool(meta.get("visible", False))
                obscured = bool(meta.get("obscured", False))
                control_sensitive = bool(meta.get("is_sensitive", False))
                if not control_matched and not drift_reason:
                    drift_reason = "指定控件不可见"
                elif obscured and not drift_reason:
                    drift_reason = "指定控件被其他元素遮挡"
                control_info = {
                    "control_id": control.get("control_id") or meta.get("control_id") or "",
                    "role": meta.get("role") or control.get("role") or "",
                    "locator": control.get("locator") or resolved_sel or build_selector(control),
                    "label": meta.get("label") or control.get("label") or "",
                    "tag": meta.get("tag") or "",
                    "input_type": meta.get("input_type") or "",
                    "sensitive": control_sensitive,
                    "visible": bool(meta.get("visible", False)),
                    "enabled": bool(meta.get("enabled", False)),
                    "obscured": obscured,
                    "checked": bool(meta.get("checked", False)),
                    "text": meta.get("text") or "",
                    "value": meta.get("value") or "",
                }

        storage_clean = (
            state.initial_storage_clean
            and page_meta.get("local_storage_len", 0) == 0
            and page_meta.get("session_storage_len", 0) == 0
        )

        return {
            "context_id": state.context_id,
            "site_origin": state.allowed_origin,
            "url": cur_url,
            "title": page_meta.get("title") or "",
            "revision": state.revision(),
            "digest": digest,
            "target_matched": target_matched,
            "control_matched": control_matched,
            "focused": (page_meta.get("visibility_state") == "visible") and (not state.page.is_closed()),
            "obscured": obscured,
            "control_sensitive": control_sensitive,
            "drift_reason": drift_reason,
            "text_excerpt": page_meta.get("excerpt") or "",
            "control_info": control_info,
            "stats": state.stats_dict(),
            "storage_clean": storage_clean,
            "observed_at_unix_ms": int(time.time() * 1000),
        }

    def op_observe(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        target_url = (params.get("url") or "").strip()
        control = params.get("control") or {}
        timeout_ms = int(params.get("timeout_ms") or 15000)
        max_bytes = int(params.get("max_bytes") or 4096)
        create_if_missing = bool(params.get("create_if_missing", True))

        state, created = self._get_or_create_context(cid, allowed_origin, create_if_missing=create_if_missing)
        # 仅在新建空白上下文时按目标 URL 执行初次只读加载；已有页面保持原状避免副作用
        cur_url = state.page.url or ""
        if (cur_url == "" or cur_url == "about:blank") and target_url:
            try:
                self._safe_goto(state, target_url, timeout_ms)
            except Exception as exc:
                if created:
                    self._discard_created_context_on_error(cid, state, exc)
                raise

        snap = self._snapshot(state, control, max_bytes, timeout_ms, scroll=False)
        return {"snapshot": snap}

    def op_navigate(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        nav_url = params["url"]
        timeout_ms = int(params.get("timeout_ms") or 15000)
        expected_obs = params.get("observation_ref") or {}
        has_explicit_context = bool(params.get("has_explicit_context", False))

        state, created = self._get_or_create_context(cid, allowed_origin, create_if_missing=not has_explicit_context)
        try:
            self._check_observation_ref(state, expected_obs)
            self._safe_goto(state, nav_url, timeout_ms)
        except Exception as exc:
            if created:
                self._discard_created_context_on_error(cid, state, exc)
            raise
        snap = self._snapshot(state, {}, 4096, timeout_ms, scroll=False)
        return {"applied": True, "snapshot": snap}

    def op_read(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        target_url = (params.get("url") or "").strip()
        control = params.get("control") or {}
        attribute = (params.get("attribute") or "").strip()
        max_bytes = int(params.get("max_bytes") or 16384)
        timeout_ms = int(params.get("timeout_ms") or 15000)
        expected_obs = params.get("observation_ref") or {}
        has_explicit_context = bool(params.get("has_explicit_context", False))

        state, created = self._get_or_create_context(cid, allowed_origin, create_if_missing=not has_explicit_context)
        if (state.page.url in ("", "about:blank")) and target_url:
            try:
                self._safe_goto(state, target_url, timeout_ms)
            except Exception as exc:
                if created:
                    self._discard_created_context_on_error(cid, state, exc)
                raise
        self._check_observation_ref(state, expected_obs)

        cur_origin = normalize_origin(state.page.url or "")
        if cur_origin != state.allowed_origin:
            raise WorkerError("target_out_of_scope", "当前页面已偏离获准站点来源", pre_action=True, policy_block=True)

        content = ""
        if control and (control.get("control_id") or control.get("locator")):
            locator, meta, _, _ = self._inspect_control(state, control, timeout_ms, scroll_into_view=True, require_unique=True)
            if meta is None:
                raise WorkerError("context_drifted", "未找到指定读取控件", pre_action=True)
            if meta.get("is_sensitive"):
                raise WorkerError("sensitive_target", f"拒绝读取敏感控件内容: {meta.get('sensitive_reason')}", pre_action=True, policy_block=True)
            raw_val = locator.evaluate(_READ_ATTR_JS, attribute, timeout=min(timeout_ms, 5000))
            content = str(raw_val or "")[:max_bytes]
        else:
            page_meta = state.page.evaluate(_READ_PAGE_SUMMARY_JS, max_bytes)
            content = (page_meta.get("excerpt") or "")[:max_bytes]

        snap = self._snapshot(state, control, min(max_bytes, 4096), timeout_ms, scroll=False)
        return {"applied": True, "content": content, "snapshot": snap}

    def op_screenshot(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        target_url = (params.get("url") or "").strip()
        control = params.get("control") or {}
        region = params.get("region")
        timeout_ms = int(params.get("timeout_ms") or 15000)
        expected_obs = params.get("observation_ref") or {}
        has_explicit_context = bool(params.get("has_explicit_context", False))

        state, created = self._get_or_create_context(cid, allowed_origin, create_if_missing=not has_explicit_context)
        if (state.page.url in ("", "about:blank")) and target_url:
            try:
                self._safe_goto(state, target_url, timeout_ms)
            except Exception as exc:
                if created:
                    self._discard_created_context_on_error(cid, state, exc)
                raise
        self._check_observation_ref(state, expected_obs)

        cur_origin = normalize_origin(state.page.url or "")
        if cur_origin != state.allowed_origin:
            raise WorkerError("target_out_of_scope", "当前页面已偏离获准站点来源，拒绝截图", pre_action=True, policy_block=True)

        scope_kind = "viewport"
        try:
            if region:
                clip = {
                    "x": float(region["x"]),
                    "y": float(region["y"]),
                    "width": float(region["width"]),
                    "height": float(region["height"]),
                }
                png_bytes = state.page.screenshot(type="png", clip=clip, full_page=False, timeout=timeout_ms)
                scope_kind = "region"
            elif control and (control.get("control_id") or control.get("locator")):
                locator, meta, _, _ = self._inspect_control(state, control, timeout_ms, scroll_into_view=True, require_unique=True)
                if meta is None:
                    raise WorkerError("context_drifted", "未找到指定截图控件", pre_action=True)
                if meta.get("is_sensitive"):
                    raise WorkerError("sensitive_target", "拒绝截取敏感凭据控件", pre_action=True, policy_block=True)
                png_bytes = locator.screenshot(type="png", timeout=timeout_ms)
                scope_kind = "control"
            else:
                png_bytes = state.page.screenshot(type="png", full_page=False, timeout=timeout_ms)
                scope_kind = "viewport"
        except WorkerError:
            raise
        except PlaywrightTimeoutError as exc:
            raise WorkerError("timeout", f"局部截图超时: {exc}")
        except PlaywrightError as exc:
            raise WorkerError("screenshot_failed", f"局部截图失败: {exc}")

        snap = self._snapshot(state, control, 2048, timeout_ms, scroll=False)
        return {
            "applied": True,
            "scope_kind": scope_kind,
            "png_base64": base64.b64encode(png_bytes).decode("ascii"),
            "byte_size": len(png_bytes),
            "snapshot": snap,
        }

    def op_input(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        control = params.get("control") or {}
        text = params.get("text", "")
        clear_first = bool(params.get("clear_first", False))
        timeout_ms = int(params.get("timeout_ms") or 15000)
        expected_obs = params.get("observation_ref") or {}

        state, _ = self._get_or_create_context(cid, allowed_origin, create_if_missing=False)
        self._check_observation_ref(state, expected_obs)

        cur_origin = normalize_origin(state.page.url or "")
        if cur_origin != state.allowed_origin:
            raise WorkerError("target_out_of_scope", "当前页面已偏离获准站点来源，拒绝输入", pre_action=True, policy_block=True)

        locator, meta, _, _ = self._inspect_control(state, control, timeout_ms, scroll_into_view=True, require_unique=True)
        if meta is None:
            raise WorkerError("context_drifted", "未定位到指定输入控件", pre_action=True)
        if meta.get("is_sensitive"):
            raise WorkerError("sensitive_target", f"拒绝向敏感控件输入: {meta.get('sensitive_reason')}", pre_action=True, policy_block=True)
        if meta.get("is_file"):
            raise WorkerError("upload_blocked", "拒绝操作文件上传控件", pre_action=True, policy_block=True)
        if not meta.get("editable"):
            raise WorkerError("invalid_input", f"目标控件({meta.get('tag')}/{meta.get('input_type')})不是可编辑非敏感文本控件", pre_action=True)
        if meta.get("tag") == "input" and ("\n" in text or "\r" in text):
            raise WorkerError("invalid_input", "单行输入框拒绝包含换行控制符（防止隐式触发表单提交）", pre_action=True)
        if not meta.get("visible") or not meta.get("enabled"):
            raise WorkerError("context_drifted", "目标输入控件不可见或已禁用", pre_action=True)
        if meta.get("obscured"):
            raise WorkerError("context_drifted", "目标输入控件被其他元素遮挡", pre_action=True)

        base_nav_blocked = state.blocked_nav_requests
        base_popups = state.blocked_popups
        base_dialogs = state.blocked_dialogs
        base_downloads = state.blocked_downloads
        base_fc = state.blocked_filechoosers
        base_submits = state.blocked_submits

        try:
            if clear_first:
                locator.fill(text, timeout=timeout_ms)
            else:
                locator.click(timeout=timeout_ms)
                locator.press_sequentially(text, timeout=timeout_ms)
        except PlaywrightTimeoutError as exc:
            raise WorkerError("timeout", f"控件输入超时: {exc}")
        except PlaywrightError as exc:
            raise WorkerError("action_failed", f"控件输入失败: {exc}")

        state.page.wait_for_timeout(50)
        self._check_post_action_blocks(state, base_nav_blocked, base_popups, base_dialogs, base_downloads, base_fc, base_submits)

        snap = self._snapshot(state, control, 2048, timeout_ms, scroll=False)
        actual_val = ""
        if snap.get("control_info"):
            actual_val = snap["control_info"].get("value", "")
        return {
            "applied": True,
            "actual_value_hash": sha256_hex(actual_val),
            "value_matched": (actual_val == text) if clear_first else (text in actual_val),
            "snapshot": snap,
        }

    def op_click(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        control = params.get("control") or {}
        timeout_ms = int(params.get("timeout_ms") or 15000)
        expected_obs = params.get("observation_ref") or {}

        state, _ = self._get_or_create_context(cid, allowed_origin, create_if_missing=False)
        self._check_observation_ref(state, expected_obs)

        cur_origin = normalize_origin(state.page.url or "")
        if cur_origin != state.allowed_origin:
            raise WorkerError("target_out_of_scope", "当前页面已偏离获准站点来源，拒绝点击", pre_action=True, policy_block=True)

        locator, meta, _, _ = self._inspect_control(state, control, timeout_ms, scroll_into_view=True, require_unique=True)
        if meta is None:
            raise WorkerError("context_drifted", "未定位到指定点击控件", pre_action=True)
        if meta.get("is_sensitive"):
            raise WorkerError("sensitive_target", f"拒绝点击敏感控件: {meta.get('sensitive_reason')}", pre_action=True, policy_block=True)
        if meta.get("is_file"):
            raise WorkerError("upload_blocked", "拒绝触发文件上传控件", pre_action=True, policy_block=True)
        if meta.get("is_download"):
            raise WorkerError("download_blocked", "拒绝点击文件下载链接", pre_action=True, policy_block=True)
        if meta.get("is_cross_origin_link"):
            raise WorkerError("target_out_of_scope", f"拒绝点击跨来源跳转链接({meta.get('href_origin') or 'unknown'})", pre_action=True, policy_block=True)
        if meta.get("is_popup_link"):
            raise WorkerError("popup_blocked", "拒绝点击新标签页/弹窗链接", pre_action=True, policy_block=True)
        if meta.get("is_submit"):
            raise WorkerError("blocked_submit", "默认拒绝表单提交按钮（type=submit）", pre_action=True, policy_block=True)
        if meta.get("is_blocked_intent"):
            raise WorkerError("blocked_submit", meta.get("blocked_intent_reason") or "默认拒绝登录/交易/上传控件", pre_action=True, policy_block=True)
        if not meta.get("visible") or not meta.get("enabled"):
            raise WorkerError("context_drifted", "目标点击控件不可见或已禁用", pre_action=True)
        if meta.get("obscured"):
            raise WorkerError("context_drifted", "目标点击控件被其他元素遮挡", pre_action=True)

        base_requests = state.blocked_requests
        base_nav_blocked = state.blocked_nav_requests
        base_popups = state.blocked_popups
        base_dialogs = state.blocked_dialogs
        base_downloads = state.blocked_downloads
        base_fc = state.blocked_filechoosers
        base_submits = state.blocked_submits

        try:
            locator.click(timeout=timeout_ms)
        except PlaywrightTimeoutError as exc:
            raise WorkerError("timeout", f"点击控件超时: {exc}")
        except PlaywrightError as exc:
            msg = str(exc)
            if state.blocked_downloads > base_downloads or "Download is starting" in msg:
                if state.blocked_downloads == base_downloads:
                    state.blocked_downloads += 1
                raise WorkerError("download_blocked", "点击触发未授权文件下载，已拦截")
            if state.blocked_submits > base_submits:
                raise WorkerError("blocked_submit", state.last_block_reason or "点击触发未授权表单提交，已拦截")
            if state.blocked_nav_requests > base_nav_blocked or "ERR_BLOCKED_BY_CLIENT" in msg:
                if state.blocked_nav_requests == base_nav_blocked and state.blocked_requests == base_requests:
                    state.record_blocked_origin("blocked", state.last_block_reason or "点击触发跨站跳转，已拦截", True)
                raise WorkerError("target_out_of_scope", state.last_block_reason or "点击触发跨站跳转，已拦截")
            raise WorkerError("action_failed", f"点击控件失败: {exc}")

        # 等待点击引发的同步/微任务 DOM 更新或重定向事件落定
        state.page.wait_for_timeout(120)
        self._check_post_action_blocks(state, base_nav_blocked, base_popups, base_dialogs, base_downloads, base_fc, base_submits)

        snap = self._snapshot(state, control, 2048, timeout_ms, scroll=False)
        return {"applied": True, "snapshot": snap}

    def _check_post_action_blocks(self, state: ContextState, base_nav: int, base_pop: int, base_dlg: int, base_dl: int, base_fc: int, base_submits: int):
        if state.blocked_popups > base_pop or state.blocked_dialogs > base_dlg:
            raise WorkerError("popup_blocked", state.last_block_reason or "动作触发未授权弹窗，已拦截")
        if state.blocked_downloads > base_dl:
            raise WorkerError("download_blocked", state.last_block_reason or "动作触发未授权下载，已拦截")
        if state.blocked_filechoosers > base_fc:
            raise WorkerError("upload_blocked", state.last_block_reason or "动作触发未授权文件上传，已拦截")
        if state.blocked_submits > base_submits:
            raise WorkerError("blocked_submit", state.last_block_reason or "动作触发未授权表单提交，已拦截")
        if state.blocked_nav_requests > base_nav:
            raise WorkerError("target_out_of_scope", state.last_block_reason or "动作触发跨站导航或重定向，已拦截")
        cur_url = state.page.url or ""
        if cur_url and cur_url != "about:blank" and normalize_origin(cur_url) != state.allowed_origin:
            raise WorkerError(
                "target_out_of_scope",
                f"动作后页面漂移至未授权来源: {normalize_origin(cur_url) or cur_url}",
                policy_block=True,
            )

    def op_verify(self, params: dict) -> dict:
        cid = params["context_id"]
        allowed_origin = params["site_origin"]
        default_control = params.get("control") or {}
        assertions = params.get("assertions") or []
        timeout_ms = int(params.get("timeout_ms") or 10000)

        state, _ = self._get_or_create_context(cid, allowed_origin, create_if_missing=False)
        snap = self._snapshot(state, default_control, 4096, timeout_ms, scroll=False)
        cur_url = snap["url"]
        cur_origin = normalize_origin(cur_url)
        page_text = snap["text_excerpt"]

        results = []
        for idx, item in enumerate(assertions):
            aid = item.get("id") or f"assert-{idx+1}"
            kind = (item.get("kind") or "").strip().lower()
            ctrl_id = (item.get("control_id") or "").strip()
            expected_val = item.get("expected_value") or ""

            ctrl_ref = {"control_id": ctrl_id} if ctrl_id else default_control
            passed = False
            actual_str = ""
            summary = ""

            if kind == "url_prefix":
                actual_str = cur_url
                passed = cur_url.startswith(expected_val)
                summary = f"URL 前缀核验{'通过' if passed else '不匹配'}"
            elif kind == "url_equals":
                actual_str = cur_url
                passed = (cur_url == expected_val)
                summary = f"URL 精确核验{'通过' if passed else '不匹配'}"
            elif kind == "site_origin":
                actual_str = cur_origin
                passed = (cur_origin == normalize_origin(expected_val))
                summary = f"站点来源核验{'通过' if passed else '不匹配'}"
            elif kind == "page_text_contains":
                actual_str = page_text
                passed = (expected_val in page_text)
                summary = f"页面文本包含核验{'通过' if passed else '不匹配'}"
            elif kind in ("control_text_equals", "control_text_contains", "control_value_equals", "control_state"):
                _, meta, _, _ = self._inspect_control(state, ctrl_ref, timeout_ms, scroll_into_view=False)
                if kind == "control_state":
                    exp_state = expected_val.strip().lower()
                    if exp_state == "missing":
                        passed = (meta is None)
                        actual_str = "missing" if meta is None else "exists"
                    elif meta is None:
                        passed = False
                        actual_str = "missing"
                    elif exp_state == "exists":
                        passed = True
                        actual_str = "exists"
                    elif exp_state == "visible":
                        passed = bool(meta.get("visible"))
                        actual_str = "visible" if passed else "hidden"
                    elif exp_state == "hidden":
                        passed = not bool(meta.get("visible"))
                        actual_str = "hidden" if passed else "visible"
                    elif exp_state == "enabled":
                        passed = bool(meta.get("enabled"))
                        actual_str = "enabled" if passed else "disabled"
                    elif exp_state == "disabled":
                        passed = not bool(meta.get("enabled"))
                        actual_str = "disabled" if passed else "enabled"
                    elif exp_state == "checked":
                        passed = bool(meta.get("checked"))
                        actual_str = "checked" if passed else "unchecked"
                    elif exp_state == "unchecked":
                        passed = not bool(meta.get("checked"))
                        actual_str = "unchecked" if passed else "checked"
                    else:
                        passed = False
                        actual_str = "unknown_state"
                    summary = f"控件状态({exp_state})核验{'通过' if passed else '不匹配'}"
                else:
                    if meta is None:
                        passed = False
                        actual_str = ""
                        summary = "未定位到待核验控件"
                    elif meta.get("is_sensitive"):
                        passed = False
                        actual_str = ""
                        summary = "拒绝核验敏感控件明文内容"
                    else:
                        if kind == "control_value_equals":
                            actual_str = (meta.get("value") or "").strip()
                            passed = (actual_str == expected_val.strip())
                            summary = f"控件值精确核验{'通过' if passed else '不匹配'}"
                        else:
                            # 对于输出文本元素优先取 text，若为空再取表单 value
                            actual_str = (meta.get("text") or meta.get("value") or "").strip()
                            if kind == "control_text_equals":
                                passed = (actual_str == expected_val.strip())
                                summary = f"控件文本精确核验{'通过' if passed else '不匹配'}"
                            else:
                                passed = (expected_val in actual_str)
                                summary = f"控件文本包含核验{'通过' if passed else '不匹配'}"
            elif kind == "blocked_requests_at_least":
                want = int(expected_val or "1")
                got = state.blocked_requests
                actual_str = str(got)
                passed = got >= want
                summary = f"越界请求拦截计数({got}>={want})核验{'通过' if passed else '不匹配'}"
            elif kind == "blocked_popups_at_least":
                want = int(expected_val or "1")
                got = state.blocked_popups + state.blocked_dialogs
                actual_str = str(got)
                passed = got >= want
                summary = f"弹窗拦截计数({got}>={want})核验{'通过' if passed else '不匹配'}"
            else:
                passed = False
                summary = f"不支持的断言类型: {kind}"

            results.append({
                "id": aid,
                "kind": kind,
                "control_id": ctrl_id or (default_control.get("control_id") or ""),
                "passed": passed,
                "summary": summary,
                "actual_hash": sha256_hex(actual_str),
            })

        return {"snapshot": snap, "assertions": results}

    def op_close_context(self, params: dict) -> dict:
        cid = params["context_id"]
        st = self.contexts.pop(cid, None)
        if st is not None:
            try:
                st.context.close()
            except Exception:
                pass
        return {"closed": True}

    def context_stats(self, req: dict):
        if not isinstance(req, dict):
            return None
        params = req.get("params") or {}
        cid = params.get("context_id")
        if cid and cid in self.contexts:
            return self.contexts[cid].stats_dict()
        return None

    def dispatch(self, req: dict) -> dict:
        op = req.get("op")
        params = req.get("params") or {}
        if op == "observe":
            return self.op_observe(params)
        if op == "navigate":
            return self.op_navigate(params)
        if op == "read":
            return self.op_read(params)
        if op == "screenshot":
            return self.op_screenshot(params)
        if op == "input":
            return self.op_input(params)
        if op == "click":
            return self.op_click(params)
        if op == "verify":
            return self.op_verify(params)
        if op == "close_context":
            return self.op_close_context(params)
        if op == "shutdown":
            self.close()
            return {"shutdown": True}
        raise WorkerError("unsupported_op", f"未知受限操作: {op}", pre_action=True)


class WorkerError(Exception):
    def __init__(
        self,
        code: str,
        message: str,
        pre_action: bool = False,
        policy_block: bool = False,
        stats: dict = None,
        context_discarded: bool = False,
    ):
        super().__init__(message)
        self.code = code
        self.message = message
        self.pre_action = pre_action
        self.policy_block = policy_block
        self.stats = stats
        self.context_discarded = context_discarded


def write_json_line(obj: dict):
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def main():
    headless = os.environ.get("TEDA_BU_HEADLESS", "1") != "0"
    vp_w = int(os.environ.get("TEDA_BU_VIEWPORT_W", "1280"))
    vp_h = int(os.environ.get("TEDA_BU_VIEWPORT_H", "800"))

    worker = BrowserWorker(headless=headless, viewport_width=vp_w, viewport_height=vp_h)

    def handle_sig(_signum, _frame):
        worker.close()
        os._exit(0)

    signal.signal(signal.SIGTERM, handle_sig)
    signal.signal(signal.SIGINT, handle_sig)

    try:
        ready = worker.start()
        write_json_line(ready)
    except WorkerError as we:
        payload = {
            "ready": False,
            "pid": os.getpid(),
            "error_code": we.code,
            "error": we.message,
        }
        if we.code == "route_web_socket_unavailable":
            payload["route_web_socket_supported"] = False
        write_json_line(payload)
        sys.exit(1)
    except Exception as exc:
        err_code = "chromium_missing" if _is_chromium_missing_error(exc) else "driver_startup_failed"
        write_json_line({
            "ready": False,
            "pid": os.getpid(),
            "error_code": err_code,
            "error": str(exc),
        })
        sys.exit(1)

    try:
        for raw_line in sys.stdin:
            line = raw_line.strip()
            if not line:
                continue
            req = None
            req_id = ""
            try:
                req = json.loads(line)
                req_id = str(req.get("id") or "")
                res = worker.dispatch(req)
                write_json_line({"id": req_id, "ok": True, "result": res})
                if req.get("op") == "shutdown":
                    break
            except WorkerError as we:
                err_obj = {
                    "id": req_id,
                    "ok": False,
                    "error_code": we.code,
                    "error": we.message,
                    "not_applied": we.pre_action,
                    "policy_block": we.policy_block,
                }
                if we.context_discarded:
                    err_obj["context_discarded"] = True
                stats = we.stats if we.stats is not None else worker.context_stats(req)
                if stats is not None:
                    err_obj["stats"] = stats
                write_json_line(err_obj)
            except Exception as exc:
                write_json_line({
                    "id": req_id,
                    "ok": False,
                    "error_code": "internal_error",
                    "error": str(exc),
                })
    finally:
        worker.close()


if __name__ == "__main__":
    main()
