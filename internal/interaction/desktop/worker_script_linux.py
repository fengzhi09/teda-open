import base64
import ctypes
import json
import os
import sys
import time

# 受限 Linux X11 + AT-SPI 独立工作进程（仅经 stdin/stdout JSON 协议通信）。
# 严禁枚举任意桌面窗口、严禁读取密码框/终端正文、严禁截取整屏或读取剪贴板。

_SENSITIVE_KEYWORDS = (
    "password", "passwd", "passphrase", "secret", "apikey", "api_key", "api-key",
    "access_token", "access-token", "auth_token", "auth-token", "private_key", "private-key",
    "credential", "pincode", "pin_code", "pin-code", "totp", "otp", "cvv",
    "密码", "口令", "密钥", "私钥", "凭据", "令牌", "动态码", "验证码",
)

_FORBIDDEN_ROLES = ("", "unknown", "invalid", "redundant-object", "password-text", "terminal")

_MAX_DEPTH = 24
_MAX_NODES = 512

# --- libX11 ctypes 绑定 ---

class _XErrorEvent(ctypes.Structure):
    _fields_ = [
        ("type", ctypes.c_int),
        ("display", ctypes.c_void_p),
        ("resourceid", ctypes.c_ulong),
        ("serial", ctypes.c_ulong),
        ("error_code", ctypes.c_ubyte),
        ("request_code", ctypes.c_ubyte),
        ("minor_code", ctypes.c_ubyte),
    ]


class _XWindowAttributes(ctypes.Structure):
    _fields_ = [
        ("x", ctypes.c_int),
        ("y", ctypes.c_int),
        ("width", ctypes.c_int),
        ("height", ctypes.c_int),
        ("border_width", ctypes.c_int),
        ("depth", ctypes.c_int),
        ("visual", ctypes.c_void_p),
        ("root", ctypes.c_ulong),
        ("c_class", ctypes.c_int),
        ("bit_gravity", ctypes.c_int),
        ("win_gravity", ctypes.c_int),
        ("backing_store", ctypes.c_int),
        ("backing_planes", ctypes.c_ulong),
        ("backing_pixel", ctypes.c_ulong),
        ("save_under", ctypes.c_int),
        ("colormap", ctypes.c_ulong),
        ("map_installed", ctypes.c_int),
        ("map_state", ctypes.c_int),
        ("all_event_masks", ctypes.c_long),
        ("your_event_mask", ctypes.c_long),
        ("do_not_propagate_mask", ctypes.c_long),
        ("override_redirect", ctypes.c_int),
        ("screen", ctypes.c_void_p),
    ]


_ERR_HANDLER_TYPE = ctypes.CFUNCTYPE(ctypes.c_int, ctypes.c_void_p, ctypes.c_void_p)
_LAST_X_ERROR = 0


def _on_x_error(_dpy, ev_ptr):
    global _LAST_X_ERROR
    try:
        ev = ctypes.cast(ev_ptr, ctypes.POINTER(_XErrorEvent)).contents
        _LAST_X_ERROR = int(ev.error_code)
    except Exception:
        _LAST_X_ERROR = 1
    return 0


_ERR_HANDLER_CB = _ERR_HANDLER_TYPE(_on_x_error)


def _normalize_role(raw):
    if not raw:
        return ""
    s = str(raw).strip().lower().replace("_", "-").replace(" ", "-")
    while "--" in s:
        s = s.replace("--", "-")
    return s


def _parse_xid(raw):
    s = str(raw or "").strip()
    if not s:
        return 0
    try:
        if s.startswith(("0x", "0X")):
            val = int(s[2:], 16)
        else:
            val = int(s, 10)
        return val if val > 0 else 0
    except ValueError:
        return 0


def _read_proc_identity(pid):
    if not pid or pid <= 0:
        return 0, ""
    try:
        with open(f"/proc/{pid}/stat", "r", encoding="utf-8", errors="replace") as f:
            stat = f.read()
        rparen = stat.rfind(")")
        lparen = stat.find("(")
        if rparen < 0 or lparen < 0 or rparen <= lparen:
            return 0, ""
        comm = stat[lparen + 1 : rparen]
        fields = stat[rparen + 2 :].split()
        if len(fields) <= 19:
            return 0, comm
        start_ticks = int(fields[19])
        try:
            with open(f"/proc/{pid}/comm", "r", encoding="utf-8", errors="replace") as cf:
                c2 = cf.read().strip()
                if c2:
                    comm = c2
        except Exception:
            pass
        return start_ticks, comm
    except Exception:
        return 0, ""


def _is_sensitive_control(role, label, desc):
    if role == "password-text":
        return True, "目标控件为密码输入框（password-text）"
    if role == "terminal":
        return True, "目标控件为终端控件（terminal）"
    for field in (label or "", desc or ""):
        low = field.lower()
        for kw in _SENSITIVE_KEYWORDS:
            if kw in low:
                return True, f"控件标识命中敏感关键字 ({kw})"
    return False, ""


def _rects_intersect(ax, ay, aw, ah, bx, by, bw, bh):
    if aw <= 0 or ah <= 0 or bw <= 0 or bh <= 0:
        return False
    return ax < bx + bw and ax + aw > bx and ay < by + bh and ay + ah > by


class _DesktopWorker:
    def __init__(self):
        self.x11 = None
        self.dpy = None
        self.root = 0
        self.atoms = {}
        self.atspi = None
        self.atspi_ready = False
        self.atspi_reason = ""
        self.gdk = None
        self.gdk_x11 = None
        self.gdk_ready = False
        self._init_x11()
        self._init_atspi()

    def _init_x11(self):
        display_name = os.environ.get("DISPLAY", "").strip()
        if not display_name:
            raise RuntimeError("DISPLAY 未配置")
        x11 = ctypes.CDLL("libX11.so.6")
        x11.XOpenDisplay.argtypes = [ctypes.c_char_p]
        x11.XOpenDisplay.restype = ctypes.c_void_p
        x11.XCloseDisplay.argtypes = [ctypes.c_void_p]
        x11.XCloseDisplay.restype = ctypes.c_int
        x11.XSetErrorHandler.argtypes = [_ERR_HANDLER_TYPE]
        x11.XSetErrorHandler.restype = ctypes.c_void_p
        x11.XDefaultRootWindow.argtypes = [ctypes.c_void_p]
        x11.XDefaultRootWindow.restype = ctypes.c_ulong
        x11.XSync.argtypes = [ctypes.c_void_p, ctypes.c_int]
        x11.XSync.restype = ctypes.c_int
        x11.XGetWindowAttributes.argtypes = [
            ctypes.c_void_p, ctypes.c_ulong, ctypes.POINTER(_XWindowAttributes)
        ]
        x11.XGetWindowAttributes.restype = ctypes.c_int
        x11.XTranslateCoordinates.argtypes = [
            ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong,
            ctypes.c_int, ctypes.c_int,
            ctypes.POINTER(ctypes.c_int), ctypes.POINTER(ctypes.c_int),
            ctypes.POINTER(ctypes.c_ulong),
        ]
        x11.XTranslateCoordinates.restype = ctypes.c_int
        x11.XQueryTree.argtypes = [
            ctypes.c_void_p, ctypes.c_ulong,
            ctypes.POINTER(ctypes.c_ulong), ctypes.POINTER(ctypes.c_ulong),
            ctypes.POINTER(ctypes.POINTER(ctypes.c_ulong)), ctypes.POINTER(ctypes.c_uint),
        ]
        x11.XQueryTree.restype = ctypes.c_int
        x11.XFree.argtypes = [ctypes.c_void_p]
        x11.XFree.restype = ctypes.c_int
        x11.XGetInputFocus.argtypes = [
            ctypes.c_void_p, ctypes.POINTER(ctypes.c_ulong), ctypes.POINTER(ctypes.c_int)
        ]
        x11.XGetInputFocus.restype = ctypes.c_int
        x11.XSetInputFocus.argtypes = [
            ctypes.c_void_p, ctypes.c_ulong, ctypes.c_int, ctypes.c_ulong
        ]
        x11.XSetInputFocus.restype = ctypes.c_int
        x11.XRaiseWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
        x11.XRaiseWindow.restype = ctypes.c_int
        x11.XInternAtom.argtypes = [ctypes.c_void_p, ctypes.c_char_p, ctypes.c_int]
        x11.XInternAtom.restype = ctypes.c_ulong
        x11.XGetWindowProperty.argtypes = [
            ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong,
            ctypes.c_long, ctypes.c_long, ctypes.c_int, ctypes.c_ulong,
            ctypes.POINTER(ctypes.c_ulong), ctypes.POINTER(ctypes.c_int),
            ctypes.POINTER(ctypes.c_ulong), ctypes.POINTER(ctypes.c_ulong),
            ctypes.POINTER(ctypes.c_void_p),
        ]
        x11.XGetWindowProperty.restype = ctypes.c_int

        x11.XSetErrorHandler(_ERR_HANDLER_CB)
        dpy = x11.XOpenDisplay(display_name.encode("utf-8"))
        if not dpy:
            raise RuntimeError(f"无法连接 X11 显示会话 {display_name}")

        self.x11 = x11
        self.dpy = dpy
        self.root = int(x11.XDefaultRootWindow(dpy))
        for name in ("_NET_WM_PID", "WM_CLASS", "_NET_WM_NAME", "WM_NAME", "UTF8_STRING"):
            self.atoms[name] = int(x11.XInternAtom(dpy, name.encode("ascii"), 0))

    def _init_atspi(self):
        try:
            import gi
            gi.require_version("Atspi", "2.0")
            from gi.repository import Atspi
            Atspi.init()
            Atspi.set_timeout(2000, 5000)
            desk = Atspi.get_desktop(0)
            if desk is None:
                self.atspi_ready = False
                self.atspi_reason = "AT-SPI 桌面根节点不可用"
                return
            self.atspi = Atspi
            self.atspi_ready = True
        except Exception as e:
            self.atspi_ready = False
            self.atspi_reason = f"AT-SPI 初始化失败: {e}"

    def _ensure_gdk(self):
        if self.gdk_ready:
            return
        import gi
        gi.require_version("Gdk", "3.0")
        gi.require_version("GdkX11", "3.0")
        gi.require_version("GdkPixbuf", "2.0")
        from gi.repository import Gdk, GdkX11
        disp = Gdk.Display.get_default()
        if disp is None:
            disp = Gdk.Display.open(os.environ.get("DISPLAY", ""))
        if disp is None:
            raise RuntimeError("GDK 无法打开 X11 显示会话")
        self.gdk = Gdk
        self.gdk_x11 = GdkX11
        self.gdk_ready = True

    def close(self):
        if self.x11 and self.dpy:
            try:
                self.x11.XCloseDisplay(self.dpy)
            except Exception:
                pass
            self.dpy = None

    def _reset_x_err(self):
        global _LAST_X_ERROR
        _LAST_X_ERROR = 0

    def _x_sync_ok(self):
        self.x11.XSync(self.dpy, 0)
        return _LAST_X_ERROR == 0

    def _get_win_attrs(self, xid):
        attrs = _XWindowAttributes()
        self._reset_x_err()
        rc = self.x11.XGetWindowAttributes(self.dpy, xid, ctypes.byref(attrs))
        ok = self._x_sync_ok()
        if rc == 0 or not ok:
            return None
        return attrs

    def _get_root_coords(self, xid):
        rx = ctypes.c_int()
        ry = ctypes.c_int()
        child = ctypes.c_ulong()
        self._reset_x_err()
        rc = self.x11.XTranslateCoordinates(
            self.dpy, xid, self.root, 0, 0, ctypes.byref(rx), ctypes.byref(ry), ctypes.byref(child)
        )
        ok = self._x_sync_ok()
        if rc == 0 or not ok:
            return 0, 0, False
        return int(rx.value), int(ry.value), True

    def _query_tree(self, xid):
        root_ret = ctypes.c_ulong()
        parent_ret = ctypes.c_ulong()
        children_ptr = ctypes.POINTER(ctypes.c_ulong)()
        nchildren = ctypes.c_uint(0)
        self._reset_x_err()
        rc = self.x11.XQueryTree(
            self.dpy, xid,
            ctypes.byref(root_ret), ctypes.byref(parent_ret),
            ctypes.byref(children_ptr), ctypes.byref(nchildren),
        )
        ok = self._x_sync_ok()
        if rc == 0 or not ok:
            return 0, 0, [], False
        kids = [int(children_ptr[i]) for i in range(int(nchildren.value))]
        if children_ptr:
            self.x11.XFree(children_ptr)
        return int(root_ret.value), int(parent_ret.value), kids, True

    def _ancestors(self, xid):
        chain = []
        cur = xid
        seen = set()
        for _ in range(32):
            if cur == 0 or cur in seen:
                break
            seen.add(cur)
            chain.append(cur)
            if cur == self.root:
                break
            _, parent, _, ok = self._query_tree(cur)
            if not ok or parent == 0:
                break
            cur = parent
        return chain

    def _top_level_under_root(self, xid):
        chain = self._ancestors(xid)
        if len(chain) >= 2 and chain[-1] == self.root:
            return chain[-2]
        return xid

    def _get_property_bytes(self, xid, prop_atom, req_type=0):
        actual_type = ctypes.c_ulong()
        actual_fmt = ctypes.c_int()
        nitems = ctypes.c_ulong()
        bytes_after = ctypes.c_ulong()
        prop_ptr = ctypes.c_void_p()
        self._reset_x_err()
        rc = self.x11.XGetWindowProperty(
            self.dpy, xid, prop_atom, 0, 1024, 0, req_type,
            ctypes.byref(actual_type), ctypes.byref(actual_fmt),
            ctypes.byref(nitems), ctypes.byref(bytes_after),
            ctypes.byref(prop_ptr),
        )
        ok = self._x_sync_ok()
        if rc != 0 or not ok or not prop_ptr.value:
            return None, 0, 0
        try:
            fmt = int(actual_fmt.value)
            cnt = int(nitems.value)
            if fmt == 8:
                data = ctypes.string_at(prop_ptr.value, cnt)
                return data, fmt, cnt
            if fmt == 32:
                # libX11 在 64 位平台上以 c_ulong 数组返回 format=32 属性
                arr = (ctypes.c_ulong * cnt).from_address(prop_ptr.value)
                return [int(arr[i]) for i in range(cnt)], fmt, cnt
            if fmt == 16:
                arr = (ctypes.c_ushort * cnt).from_address(prop_ptr.value)
                return [int(arr[i]) for i in range(cnt)], fmt, cnt
            return None, fmt, cnt
        finally:
            self.x11.XFree(prop_ptr)

    def _get_window_pid(self, xid):
        vals, fmt, cnt = self._get_property_bytes(xid, self.atoms["_NET_WM_PID"], 0)
        if fmt == 32 and cnt >= 1 and vals:
            return int(vals[0])
        return 0

    def _get_window_class(self, xid):
        raw, fmt, cnt = self._get_property_bytes(xid, self.atoms["WM_CLASS"], 0)
        if fmt == 8 and cnt > 0 and raw:
            parts = [p.decode("utf-8", errors="replace").strip() for p in raw.split(b"\x00") if p]
            if len(parts) >= 2:
                return f"{parts[0]}:{parts[1]}", parts[1] or parts[0]
            if len(parts) == 1:
                return parts[0], parts[0]
        return "", ""

    def _get_window_title(self, xid):
        raw, fmt, cnt = self._get_property_bytes(xid, self.atoms["_NET_WM_NAME"], self.atoms["UTF8_STRING"])
        if fmt == 8 and cnt > 0 and raw:
            return raw.decode("utf-8", errors="replace")
        raw, fmt, cnt = self._get_property_bytes(xid, self.atoms["WM_NAME"], 0)
        if fmt == 8 and cnt > 0 and raw:
            return raw.decode("utf-8", errors="replace")
        return ""

    def _inspect_focus_and_occlusion(self, xid, win_rect):
        focus_w = ctypes.c_ulong(0)
        revert = ctypes.c_int(0)
        self._reset_x_err()
        self.x11.XGetInputFocus(self.dpy, ctypes.byref(focus_w), ctypes.byref(revert))
        self._x_sync_ok()

        fw = int(focus_w.value)
        focused = False
        focused_by_other = False
        focused_wid = ""

        target_top = self._top_level_under_root(xid)
        if fw not in (0, 1, self.root):
            f_chain = self._ancestors(fw)
            f_top = self._top_level_under_root(fw)
            if fw == xid or xid in f_chain or (target_top != self.root and f_top == target_top):
                focused = True
                focused_wid = hex(fw)
            else:
                focused_by_other = True
                focused_wid = hex(fw)

        # 基于 XQueryTree(root) 精确 Z 序检查是否存在位于目标之上的可见重叠窗口
        obscured = False
        obscuring = []
        _, _, root_kids, ok = self._query_tree(self.root)
        if ok and target_top in root_kids:
            idx = root_kids.index(target_top)
            wx, wy, ww, wh = win_rect
            for sib in root_kids[idx + 1 :]:
                if sib == xid or sib == target_top:
                    continue
                s_attrs = self._get_win_attrs(sib)
                if s_attrs is None:
                    continue
                # map_state == 2 (IsViewable), c_class == 1 (InputOutput)
                if s_attrs.map_state != 2 or s_attrs.c_class != 1:
                    continue
                if s_attrs.width <= 0 or s_attrs.height <= 0:
                    continue
                sx, sy, cok = self._get_root_coords(sib)
                if not cok:
                    continue
                if _rects_intersect(wx, wy, ww, wh, sx, sy, s_attrs.width, s_attrs.height):
                    obscured = True
                    obscuring.append(hex(sib))

        return focused, focused_by_other, focused_wid, obscured, obscuring

    def _find_atspi_frame(self, pid, title, win_rect):
        if not self.atspi_ready or pid <= 0:
            return None, False, False
        Atspi = self.atspi
        desk = Atspi.get_desktop(0)
        if desk is None:
            return None, False, False

        candidates = []
        n_apps = desk.get_child_count()
        for i in range(n_apps):
            app = desk.get_child_at_index(i)
            if app is None:
                continue
            try:
                if app.get_process_id() != pid:
                    continue
                app.clear_cache()
            except Exception:
                continue
            for j in range(app.get_child_count()):
                ch = app.get_child_at_index(j)
                if ch is None:
                    continue
                try:
                    role = _normalize_role(ch.get_role_name())
                    if role not in ("frame", "dialog", "window", "alert"):
                        continue
                    states = [s.value_nick for s in ch.get_state_set().get_states()]
                    if "showing" not in states and "visible" not in states:
                        continue
                    name = ch.get_name() or ""
                    ext = None
                    if ch.get_component_iface() is not None:
                        r = Atspi.Component.get_extents(ch, Atspi.CoordType.SCREEN)
                        ext = (int(r.x), int(r.y), int(r.width), int(r.height))
                    candidates.append((ch, name, ext))
                except Exception:
                    continue

        if not candidates:
            return None, False, False

        wx, wy, ww, wh = win_rect
        exact_geo = []
        title_only = []
        for ch, name, ext in candidates:
            title_ok = (not title) or (name == title)
            geo_ok = False
            if ext is not None and ext[2] > 0 and ext[3] > 0:
                dx = abs(ext[0] - wx)
                dy = abs(ext[1] - wy)
                dw = abs(ext[2] - ww)
                dh = abs(ext[3] - wh)
                if dx <= 8 and dy <= 8 and dw <= 16 and dh <= 40:
                    geo_ok = True
            if geo_ok and title_ok:
                exact_geo.append(ch)
            elif title_ok:
                title_only.append(ch)

        if len(exact_geo) == 1:
            return exact_geo[0], True, False
        if len(exact_geo) > 1:
            return None, False, True
        if len(title_only) == 1 and len(candidates) == 1:
            return title_only[0], True, False
        if len(title_only) > 1:
            return None, False, True
        return None, False, False

    def _collect_controls(self, frame, win_rect, max_read_bytes):
        Atspi = self.atspi
        wx, wy, _, _ = win_rect
        controls = []
        nodes_by_id = {}
        visited = [0]

        def walk(node, path, depth):
            if depth > _MAX_DEPTH or visited[0] >= _MAX_NODES:
                return
            visited[0] += 1
            try:
                raw_role = node.get_role_name() or ""
                role = _normalize_role(raw_role)
                label = node.get_name() or ""
                desc = node.get_description() or ""
                st_set = node.get_state_set()
                states = [s.value_nick for s in st_set.get_states()] if st_set else []
                st_lookup = set(states)

                sensitive, sens_reason = _is_sensitive_control(role, label, desc)
                ctrl_id = f"atspi:{path}:{role or 'unknown'}"
                locator = f"atspi:path={path};role={role or 'unknown'}"
                if label and not sensitive:
                    locator += f";name={label}"

                editable = "editable" in st_lookup
                enabled = ("enabled" in st_lookup) and ("sensitive" in st_lookup)
                showing = "showing" in st_lookup
                visible = "visible" in st_lookup
                focused = "focused" in st_lookup
                checked = "checked" in st_lookup
                read_only = "read-only" in st_lookup

                has_text = node.get_text_iface() is not None
                has_edit = node.get_editable_text_iface() is not None
                has_act = node.get_action_iface() is not None
                actions = []
                if has_act:
                    try:
                        n_act = Atspi.Action.get_n_actions(node)
                        for k in range(n_act):
                            an = Atspi.Action.get_action_name(node, k)
                            if an:
                                actions.append(an)
                    except Exception:
                        pass

                bounds = {"x": 0, "y": 0, "width": 0, "height": 0}
                if node.get_component_iface() is not None:
                    try:
                        r = Atspi.Component.get_extents(node, Atspi.CoordType.SCREEN)
                        if r.width > 0 and r.height > 0:
                            bounds = {
                                "x": int(r.x) - wx,
                                "y": int(r.y) - wy,
                                "width": int(r.width),
                                "height": int(r.height),
                            }
                    except Exception:
                        pass

                text_val = ""
                # 底层防线：绝不读取密码框或终端控件正文
                if has_text and not sensitive and role not in ("password-text", "terminal"):
                    try:
                        raw_txt = Atspi.Text.get_text(node, 0, -1) or ""
                        if max_read_bytes > 0 and len(raw_txt.encode("utf-8")) > max_read_bytes:
                            raw_txt = raw_txt.encode("utf-8")[:max_read_bytes].decode("utf-8", errors="ignore")
                        text_val = raw_txt
                    except Exception:
                        text_val = ""

                entry = {
                    "control_id": ctrl_id,
                    "role": role,
                    "raw_role": raw_role,
                    "locator": locator,
                    "label": label,
                    "description": desc,
                    "sensitive": sensitive,
                    "sensitive_reason": sens_reason,
                    "editable": editable,
                    "enabled": enabled,
                    "showing": showing,
                    "visible": visible,
                    "focused": focused,
                    "checked": checked,
                    "read_only": read_only,
                    "supports_text": has_text,
                    "supports_edit": has_edit,
                    "supports_action": has_act,
                    "actions": actions,
                    "states": sorted(states),
                    "bounds": bounds,
                    "text": text_val,
                }
                controls.append(entry)
                nodes_by_id[ctrl_id] = (node, entry)

                n_ch = node.get_child_count()
                for idx in range(n_ch):
                    ch = node.get_child_at_index(idx)
                    if ch is not None:
                        sub_path = f"{path}/{idx}" if path != "root" else str(idx)
                        walk(ch, sub_path, depth + 1)
            except Exception:
                return

        walk(frame, "root", 0)
        return controls, nodes_by_id

    def op_probe(self):
        return {
            "available": self.dpy is not None and self.atspi_ready,
            "session_type": "x11",
            "display": os.environ.get("DISPLAY", ""),
            "atspi_available": self.atspi_ready,
            "reason": "" if self.atspi_ready else self.atspi_reason,
        }

    def _inspect_window_internal(self, params):
        xid = _parse_xid(params.get("window_id"))
        if xid == 0:
            raise ValueError("非法 window_id")
        attrs = self._get_win_attrs(xid)
        if attrs is None:
            return {"exists": False, "window_id": hex(xid), "atspi_available": self.atspi_ready}, {}

        viewable = attrs.map_state == 2
        rx, ry, cok = self._get_root_coords(xid)
        if not cok:
            rx, ry = int(attrs.x), int(attrs.y)
        win_rect = (rx, ry, int(attrs.width), int(attrs.height))

        pid = self._get_window_pid(xid)
        start_ticks, proc_comm = _read_proc_identity(pid)
        wm_class, app_id = self._get_window_class(xid)
        title = self._get_window_title(xid)
        if not app_id and proc_comm:
            app_id = proc_comm

        focused, focused_by_other, focused_wid, obscured, obscuring = self._inspect_focus_and_occlusion(
            xid, win_rect
        )

        snap = {
            "exists": True,
            "viewable": viewable,
            "window_id": hex(xid),
            "app_id": app_id,
            "wm_class": wm_class,
            "window_title": title,
            "process_id": pid,
            "process_start_ticks": start_ticks,
            "process_comm": proc_comm,
            "bounds": {"x": rx, "y": ry, "width": int(attrs.width), "height": int(attrs.height)},
            "focused": focused,
            "focused_by_other": focused_by_other,
            "focused_window_id": focused_wid,
            "obscured": obscured,
            "obscuring_windows": obscuring,
            "atspi_available": self.atspi_ready,
            "atspi_matched": False,
            "ambiguous_window": False,
            "controls": [],
        }

        nodes_by_id = {}
        if params.get("include_controls", True) and viewable and self.atspi_ready and pid > 0:
            frame, matched, ambiguous = self._find_atspi_frame(pid, title, win_rect)
            snap["atspi_matched"] = matched
            snap["ambiguous_window"] = ambiguous
            if matched and frame is not None:
                max_read = int(params.get("max_read_bytes") or 65536)
                controls, nodes_by_id = self._collect_controls(frame, win_rect, max_read)
                snap["controls"] = controls
        return snap, nodes_by_id

    def _verify_expected_process(self, snap, params):
        if not snap.get("exists") or not snap.get("viewable"):
            return "window_not_found", "目标原生窗口不存在或不可见"
        exp_pid = int(params.get("expected_pid") or 0)
        if exp_pid > 0 and snap.get("process_id") != exp_pid:
            return "drifted", f"窗口所属进程 PID 已变化 ({snap.get('process_id')} != {exp_pid})"
        exp_ticks = int(params.get("expected_start_ticks") or 0)
        if exp_ticks > 0 and snap.get("process_start_ticks") != exp_ticks:
            return "drifted", "进程启动时间已变化（疑似 PID 复用或进程重建）"
        return "", ""

    def op_inspect_window(self, params):
        snap, _ = self._inspect_window_internal(params)
        return snap

    def op_capture_window(self, params):
        snap, _ = self._inspect_window_internal({
            "window_id": params.get("window_id"),
            "include_controls": False,
        })
        code, msg = self._verify_expected_process(snap, params)
        if code:
            return None, code, msg
        if snap.get("obscured"):
            return None, "obscured", "目标窗口被上方窗口遮挡，拒绝局部截图以防泄露其他窗口内容"

        bounds = snap["bounds"]
        w = int(bounds["width"])
        h = int(bounds["height"])
        region = params.get("region")
        rx, ry, rw, rh = 0, 0, w, h
        if region is not None:
            rx = int(region.get("x", 0))
            ry = int(region.get("y", 0))
            rw = int(region.get("width", 0))
            rh = int(region.get("height", 0))
            if rx < 0 or ry < 0 or rw <= 0 or rh <= 0 or rx + rw > w or ry + rh > h:
                return None, "invalid", "局部截图区域越出目标窗口边界"

        self._ensure_gdk()
        xid = _parse_xid(params.get("window_id"))
        disp = self.gdk.Display.get_default()
        self.gdk.error_trap_push()
        try:
            disp.sync()
            gwin = self.gdk_x11.X11Window.foreign_new_for_display(disp, xid)
            if gwin is None:
                return None, "window_not_found", "无法绑定目标 X11 窗口句柄"
            pb = self.gdk.pixbuf_get_from_window(gwin, rx, ry, rw, rh)
            disp.sync()
        finally:
            err_code = self.gdk.error_trap_pop()
        if err_code != 0 or pb is None:
            return None, "drifted", f"窗口局部截图失败（XError={err_code}）"

        ok, png_bytes = pb.save_to_bufferv("png", [], [])
        if not ok or not png_bytes:
            return None, "error", "PNG 编码失败"
        max_bytes = int(params.get("max_bytes") or (8 * 1024 * 1024))
        if len(png_bytes) > max_bytes:
            return None, "invalid", f"截图字节数超过上限 ({len(png_bytes)} > {max_bytes})"

        return {
            "media_type": "image/png",
            "png_base64": base64.b64encode(png_bytes).decode("ascii"),
            "width": int(pb.get_width()),
            "height": int(pb.get_height()),
        }, "", ""

    def op_focus_window(self, params):
        snap, _ = self._inspect_window_internal({
            "window_id": params.get("window_id"),
            "include_controls": False,
        })
        code, msg = self._verify_expected_process(snap, params)
        if code:
            return None, code, msg
        if snap.get("obscured"):
            return None, "obscured", "目标窗口被遮挡，拒绝聚焦"
        if snap.get("focused_by_other"):
            return None, "unfocused", f"另一窗口 ({snap.get('focused_window_id')}) 当前持有焦点，拒绝抢焦"

        xid = _parse_xid(params.get("window_id"))
        if not snap.get("focused"):
            self._reset_x_err()
            self.x11.XRaiseWindow(self.dpy, xid)
            self.x11.XSetInputFocus(self.dpy, xid, 2, 0)  # RevertToParent=2, CurrentTime=0
            if not self._x_sync_ok():
                return None, "drifted", "聚焦目标窗口时 X11 返回错误"
            time.sleep(0.03)

        after_snap, _ = self._inspect_window_internal({
            "window_id": params.get("window_id"),
            "include_controls": True,
        })
        if not after_snap.get("focused"):
            return None, "unfocused", "聚焦后重读核验未获得焦点"
        return after_snap, "", ""

    def op_click_control(self, params):
        snap, nodes = self._inspect_window_internal({
            "window_id": params.get("window_id"),
            "include_controls": True,
        })
        code, msg = self._verify_expected_process(snap, params)
        if code:
            return {"applied": False, "not_applied": True, "drift_code": code, "detail": msg}
        if snap.get("ambiguous_window"):
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "同进程存在同名同位置歧义窗口"}
        if snap.get("obscured"):
            return {"applied": False, "not_applied": True, "drift_code": "obscured", "detail": "目标窗口被遮挡，拒绝点击"}
        if not snap.get("focused"):
            return {"applied": False, "not_applied": True, "drift_code": "unfocused", "detail": "目标窗口当前失焦，拒绝点击"}

        cid = str(params.get("control_id") or "")
        exp_role = _normalize_role(params.get("expected_role") or "")
        pair = nodes.get(cid)
        if not pair:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": f"控件 {cid} 不存在"}
        node, entry = pair
        if entry["sensitive"] or entry["role"] in _FORBIDDEN_ROLES:
            return {"applied": False, "not_applied": True, "drift_code": "sensitive", "detail": "拒绝点击敏感、密码、终端或未知角色控件"}
        if exp_role and entry["role"] != exp_role:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "控件角色在执行前发生变化"}
        if not entry["enabled"]:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "目标控件已禁用"}

        Atspi = self.atspi
        method = ""
        ok = False
        if entry["supports_action"] and entry["actions"]:
            chosen = 0
            for idx, name in enumerate(entry["actions"]):
                if name.lower() in ("click", "press", "activate"):
                    chosen = idx
                    break
            ok = bool(Atspi.Action.do_action(node, chosen))
            method = f"atspi.action:{entry['actions'][chosen]}"
        elif entry["role"] in ("text", "entry") and node.get_component_iface() is not None:
            ok = bool(Atspi.Component.grab_focus(node))
            method = "atspi.component.grab_focus"
        else:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "目标控件不支持受控 AT-SPI 点击"}

        time.sleep(0.03)
        return {
            "applied": ok,
            "not_applied": not ok,
            "method": method,
            "detail": "定向控件点击已执行" if ok else "AT-SPI 点击返回未执行",
        }

    def op_input_text(self, params):
        snap, nodes = self._inspect_window_internal({
            "window_id": params.get("window_id"),
            "include_controls": True,
        })
        code, msg = self._verify_expected_process(snap, params)
        if code:
            return {"applied": False, "not_applied": True, "drift_code": code, "detail": msg}
        if snap.get("ambiguous_window"):
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "同进程存在同名同位置歧义窗口"}
        if snap.get("obscured"):
            return {"applied": False, "not_applied": True, "drift_code": "obscured", "detail": "目标窗口被遮挡，拒绝输入"}
        if not snap.get("focused"):
            return {"applied": False, "not_applied": True, "drift_code": "unfocused", "detail": "目标窗口当前失焦，拒绝输入"}

        cid = str(params.get("control_id") or "")
        exp_role = _normalize_role(params.get("expected_role") or "")
        text = str(params.get("text") or "")
        clear_first = bool(params.get("clear_first", False))

        pair = nodes.get(cid)
        if not pair:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": f"控件 {cid} 不存在"}
        node, entry = pair
        if entry["sensitive"] or entry["role"] in _FORBIDDEN_ROLES:
            return {"applied": False, "not_applied": True, "drift_code": "sensitive", "detail": "拒绝向敏感、密码、终端或未知控件输入"}
        if exp_role and entry["role"] != exp_role:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "控件角色在执行前发生变化"}
        if not entry["editable"] or not entry["enabled"] or entry["read_only"] or not entry["supports_edit"]:
            return {"applied": False, "not_applied": True, "drift_code": "drifted", "detail": "目标控件不可编辑或已禁用"}

        Atspi = self.atspi
        before = ""
        if node.get_text_iface() is not None:
            before = Atspi.Text.get_text(node, 0, -1) or ""
        desired = text if clear_first else (before + text)

        ok = bool(Atspi.EditableText.set_text_contents(node, desired))
        method = "atspi.editable_text.set_text_contents"
        if not ok and not clear_first:
            cc = Atspi.Text.get_character_count(node) if node.get_text_iface() is not None else len(before)
            ok = bool(Atspi.EditableText.insert_text(node, cc, text, len(text.encode("utf-8"))))
            method = "atspi.editable_text.insert_text"

        time.sleep(0.03)
        read_back = ""
        if node.get_text_iface() is not None:
            read_back = Atspi.Text.get_text(node, 0, -1) or ""
        return {
            "applied": ok,
            "not_applied": not ok,
            "method": method,
            "detail": "定向控件草稿写入已执行" if ok else "AT-SPI EditableText 写入失败",
            "read_back": read_back,
        }


def _send(obj):
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def main():
    try:
        worker = _DesktopWorker()
    except Exception as e:
        # 即使初始化失败也先按协议响应第一条请求再退出，方便宿主拿到结构化原因
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            try:
                req = json.loads(line)
                rid = req.get("id", 0)
            except Exception:
                rid = 0
            _send({"id": rid, "ok": False, "code": "unavailable", "error": str(e)})
            break
        return 0

    try:
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            rid = 0
            try:
                req = json.loads(line)
                rid = req.get("id", 0)
                op = str(req.get("op") or "")
                params = req.get("params") or {}
                if op == "shutdown":
                    _send({"id": rid, "ok": True, "result": {"closed": True}})
                    break
                if op == "probe":
                    _send({"id": rid, "ok": True, "result": worker.op_probe()})
                elif op == "inspect_window":
                    _send({"id": rid, "ok": True, "result": worker.op_inspect_window(params)})
                elif op == "capture_window":
                    res, code, msg = worker.op_capture_window(params)
                    if code:
                        _send({"id": rid, "ok": False, "code": code, "error": msg})
                    else:
                        _send({"id": rid, "ok": True, "result": res})
                elif op == "focus_window":
                    res, code, msg = worker.op_focus_window(params)
                    if code:
                        _send({"id": rid, "ok": False, "code": code, "error": msg})
                    else:
                        _send({"id": rid, "ok": True, "result": res})
                elif op == "click_control":
                    _send({"id": rid, "ok": True, "result": worker.op_click_control(params)})
                elif op == "input_text":
                    _send({"id": rid, "ok": True, "result": worker.op_input_text(params)})
                else:
                    _send({"id": rid, "ok": False, "code": "invalid", "error": f"不支持的受限操作: {op}"})
            except Exception as e:
                _send({"id": rid, "ok": False, "code": "error", "error": str(e)})
    finally:
        worker.close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
