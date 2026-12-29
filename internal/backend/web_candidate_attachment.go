package backend

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// candidateChunkBytes 是附件转发每次读取与暂存的上限：整包绝不进入内存，只多保留最后一块待最终复核。
const candidateChunkBytes = 64 << 10

// candidateForwardHeaders 是允许原样向下游转发的附件头；凭据、Set-Cookie、Location 与其他上游头一律不转发。
var candidateForwardHeaders = []string{
	"Content-Disposition", uiprotocol.WebResourceInstanceHeader, uiprotocol.WebResourceWorkspaceHeader,
	uiprotocol.WebCandidateBindingHeader, uiprotocol.WebCandidateTreeHeader, uiprotocol.WebCandidatePatchHeader,
	uiprotocol.WebCandidateFileNameHeader, uiprotocol.WebCandidateAPKSHA256Header, uiprotocol.WebCandidateWebSHA256Header,
}

// CandidateAttachment 是响应头已逐项核验的只读候选附件，只携带允许转发的头与限长转发所需事实。
type CandidateAttachment struct {
	Kind   string
	Size   int64       // APK 与网页 ZIP 的声明正长度；源码 ZIP 为 -1（chunked，长度未知）
	Digest string      // APK 与网页 ZIP 的整包 SHA256；源码 ZIP 为空
	Header http.Header // 仅含 candidateForwardHeaders 中上游确实给出的头
}

// CandidateForwardGuard 是附件转发期间的授权复核钩子，各层按自己掌握的事实实现：
//   - Authorized 在发头前与每次写出前调用，应保持廉价（如比对会话快照）；
//   - Settled 在最后一块写出前调用一次，承载较重的最终复核（如冻结绑定），可为 nil。
type CandidateForwardGuard struct {
	Authorized func() bool
	Settled    func() bool
}

func validCandidateKind(kind string) bool {
	return kind == "source" || kind == "apk" || kind == "web"
}

func candidateContentType(kind string) string {
	if kind == "apk" {
		return "application/vnd.android.package-archive"
	}
	return "application/zip"
}

// CandidateBindingMatches 把不透明绑定头解码出的证据与原取件请求逐项比对：
// task/run/candidate/goal/workspace_ref/patch 必须一致，verifier 仅在请求给出时比对。
func CandidateBindingMatches(binding CodingCandidateReadBinding, req uiprotocol.WebCandidateDownloadRequest) bool {
	return binding.TaskID == req.TaskID && binding.Run == req.ExpectedRun && binding.CandidateID == req.ExpectedCandidateID &&
		binding.WorkspaceRef == req.ExpectedWorkspaceRef && binding.GoalID == req.ExpectedGoalID &&
		binding.PatchDigest == req.ExpectedPatchDigest && verification.IsSHA256Hex(binding.TreeDigest) &&
		(strings.TrimSpace(req.ExpectedVerifierDigest) == "" || binding.VerifierDigest == strings.TrimSpace(req.ExpectedVerifierDigest))
}

// NewCandidateAttachment 供产出附件的目标后台按已校验收据构造附件；绑定与请求不一致或收据越界时返回问题。
func NewCandidateAttachment(kind string, req uiprotocol.WebCandidateDownloadRequest, binding CodingCandidateReadBinding,
	instance, workspace, fileName, digest string, size int64) (*CandidateAttachment, *uiprotocol.Problem) {
	reject := func(message string) (*CandidateAttachment, *uiprotocol.Problem) {
		return nil, problem(uiprotocol.CodeEvidenceUnavailable, message, false)
	}
	if !validCandidateKind(kind) || !CandidateBindingMatches(binding, req) {
		return reject("冻结候选绑定与当前任务运行不一致，已拒绝取件。")
	}
	if fileName == "" || strings.ContainsAny(fileName, `/\`) {
		return reject("候选附件文件名无效，已拒绝取件。")
	}
	att := &CandidateAttachment{Kind: kind, Size: -1}
	digestHeader := ""
	if kind != "source" {
		if size <= 0 || size > uiprotocol.WebResourceMaxBytes || !verification.IsSHA256Hex(digest) {
			return reject("候选附件长度或摘要无效，已拒绝取件。")
		}
		att.Size, att.Digest = size, digest
		digestHeader = uiprotocol.WebCandidateWebSHA256Header
		if kind == "apk" {
			digestHeader = uiprotocol.WebCandidateAPKSHA256Header
		}
	}
	att.Header = http.Header{}
	att.Header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fileName}))
	att.Header.Set(uiprotocol.WebResourceInstanceHeader, instance)
	att.Header.Set(uiprotocol.WebResourceWorkspaceHeader, workspace)
	att.Header.Set(uiprotocol.WebCandidateBindingHeader, CandidateBindingHeader(binding))
	att.Header.Set(uiprotocol.WebCandidateTreeHeader, binding.TreeDigest)
	att.Header.Set(uiprotocol.WebCandidatePatchHeader, binding.PatchDigest)
	att.Header.Set(uiprotocol.WebCandidateFileNameHeader, fileName)
	if digestHeader != "" {
		att.Header.Set(digestHeader, digest)
	}
	return att, nil
}

// VerifyCandidateAttachment 供转发层在发出任何响应头之前核对上游 200 响应确为当前请求的候选附件：
// 经宿主认证设置的 Teda-Web-Session-Instance、项目与实例、固定 MIME 与 attachment、no-store/nosniff/CSP、
// 无 Set-Cookie 与 Location、不透明绑定头与原请求全部冻结字段、树与补丁摘要，
// 以及 APK 与网页 ZIP 的整包 SHA256 和 256 MiB 内的声明正长度（且与 HTTP 帧长度一致）。任一不符返回 nil。
func VerifyCandidateAttachment(kind string, request []byte, resp *http.Response, instance, workspace string) *CandidateAttachment {
	if !validCandidateKind(kind) || resp == nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	header := resp.Header
	digestHeader := ""
	att := &CandidateAttachment{Kind: kind, Size: -1}
	if kind != "source" {
		digestHeader = uiprotocol.WebCandidateWebSHA256Header
		if kind == "apk" {
			digestHeader = uiprotocol.WebCandidateAPKSHA256Header
		}
	}
	required := slices.Clone(candidateForwardHeaders)
	if kind == "source" {
		required = required[:len(required)-2] // 源码 ZIP 由后台流式生成，只有冻结树与补丁摘要，没有整包 SHA256 与长度。
	} else {
		// 仅要求对应平台的整包 SHA256 头，不能同时要求 APK 与网页两种摘要头。
		required = slices.DeleteFunc(required, func(key string) bool {
			return key == uiprotocol.WebCandidateAPKSHA256Header || key == uiprotocol.WebCandidateWebSHA256Header
		})
		required = append(required, digestHeader, "Content-Length")
	}
	for _, key := range required {
		if len(header.Values(key)) != 1 {
			return nil
		}
	}
	instances := header.Values(WebSessionInstanceHeader)
	disposition, params, err := mime.ParseMediaType(header.Get("Content-Disposition"))
	var req uiprotocol.WebCandidateDownloadRequest
	var binding CodingCandidateReadBinding
	raw, bindErr := base64.RawURLEncoding.DecodeString(header.Get(uiprotocol.WebCandidateBindingHeader))
	if len(instances) != 1 || instances[0] != instance || err != nil || disposition != "attachment" ||
		params["filename"] == "" || strings.ContainsAny(params["filename"], `/\`) ||
		header.Get(uiprotocol.WebCandidateFileNameHeader) != params["filename"] ||
		header.Get("Content-Type") != candidateContentType(kind) || header.Get("Cache-Control") != "no-store" ||
		header.Get("Content-Security-Policy") != candidateDownloadCSP || header.Get("X-Content-Type-Options") != "nosniff" ||
		header.Get(uiprotocol.WebResourceInstanceHeader) != instance || header.Get(uiprotocol.WebResourceWorkspaceHeader) != workspace ||
		len(header.Values("Set-Cookie")) != 0 || len(header.Values("Location")) != 0 ||
		bindErr != nil || uiprotocol.DecodeStrict(request, &req) != nil || uiprotocol.DecodeStrict(raw, &binding) != nil ||
		!CandidateBindingMatches(binding, req) ||
		header.Get(uiprotocol.WebCandidateTreeHeader) != binding.TreeDigest ||
		header.Get(uiprotocol.WebCandidatePatchHeader) != binding.PatchDigest {
		return nil
	}
	if digestHeader != "" {
		declared, err := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
		if err != nil || declared <= 0 || declared > uiprotocol.WebResourceMaxBytes || resp.ContentLength != declared ||
			!verification.IsSHA256Hex(header.Get(digestHeader)) {
			return nil
		}
		att.Size, att.Digest = declared, header.Get(digestHeader)
	}
	att.Header = make(http.Header, len(candidateForwardHeaders))
	for _, key := range candidateForwardHeaders {
		if values := header.Values(key); len(values) != 0 {
			att.Header[http.CanonicalHeaderKey(key)] = slices.Clone(values)
		}
	}
	return att
}

// ForwardCandidateAttachment 先复核授权，再发出附件头并限长转发正文，整包绝不进入内存：
//   - APK 与网页 ZIP 按声明长度转发，边转发边计算 SHA256；最后一块留到实际字节、摘要、授权与最终复核
//     全部通过后再写，不完整的响应不会被浏览器当作完整下载；
//   - 源码 ZIP 以 chunked 转发且不写 Content-Length，至多写出 256 MiB，只额外读取 1 字节判断是否超限，
//     该字节不写出；上游截断、取消或超限都判为失败。
//
// 短流、损坏或授权变化返回 ok=false。headersSent=false 时响应头尚未发出，调用方应改写结构化错误；
// headersSent=true 时调用方必须中止连接（http.ErrAbortHandler），不得留下被静默截断的成功附件。
func ForwardCandidateAttachment(w http.ResponseWriter, body io.Reader, att *CandidateAttachment, guard CandidateForwardGuard) (ok, headersSent bool) {
	if att == nil || body == nil || guard.Authorized == nil || !guard.Authorized() {
		return false, false
	}
	write := func(p []byte) bool {
		if !guard.Authorized() {
			return false
		}
		_, err := w.Write(p)
		return err == nil
	}
	settle := func() bool { return guard.Authorized() && (guard.Settled == nil || guard.Settled()) }
	att.writeHeader(w)
	if att.Size >= 0 {
		return forwardCandidateFixed(body, att, write, settle)
	}
	return forwardCandidateChunked(body, write, settle)
}

// candidateBodyEnds 只额外读取 1 字节判断上游是否恰好结束：还有数据即超限，非 EOF 错误即截断或取消。
func candidateBodyEnds(body io.Reader) bool {
	var extra [1]byte
	for {
		n, err := body.Read(extra[:])
		if n != 0 {
			return false
		}
		if err != nil {
			return err == io.EOF
		}
	}
}

func forwardCandidateFixed(body io.Reader, att *CandidateAttachment, write func([]byte) bool, settle func() bool) (ok, headersSent bool) {
	hash := sha256.New()
	buffer := make([]byte, candidateChunkBytes)
	held := make([]byte, 0, candidateChunkBytes)
	for remaining := att.Size; remaining > 0; {
		chunk := buffer[:min(int64(len(buffer)), remaining)]
		// 声明长度内的字节必须全部读到：短流、取消或上游损坏都不得被当作完整附件。
		if _, err := io.ReadFull(body, chunk); err != nil {
			return false, true
		}
		remaining -= int64(len(chunk))
		hash.Write(chunk)
		if len(held) != 0 && !write(held) {
			return false, true
		}
		held = append(held[:0], chunk...)
	}
	if !candidateBodyEnds(body) || !settle() || hex.EncodeToString(hash.Sum(nil)) != att.Digest || !write(held) {
		return false, true
	}
	return true, true
}

func forwardCandidateChunked(body io.Reader, write func([]byte) bool, settle func() bool) (ok, headersSent bool) {
	limited := &io.LimitedReader{R: body, N: uiprotocol.WebResourceMaxBytes}
	buffer := make([]byte, candidateChunkBytes)
	for {
		n, err := limited.Read(buffer)
		if n > 0 && !write(buffer[:n]) {
			return false, true
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, true // 上游截断（unexpected EOF）、取消或损坏：不静默短流成功。
		}
	}
	return candidateBodyEnds(body) && settle(), true
}

func (a *CandidateAttachment) writeHeader(w http.ResponseWriter) {
	header := w.Header()
	for key, values := range a.Header {
		header[key] = values
	}
	header.Set("Content-Type", candidateContentType(a.Kind))
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", candidateDownloadCSP)
	if a.Size >= 0 {
		header.Set("Content-Length", strconv.FormatInt(a.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
}
