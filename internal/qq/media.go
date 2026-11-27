package qq

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
)

// 入站附件下载。
//
// 为什么必须即时下载：QQ 给的 attachments[].url 是带签名的临时地址，
// 有效期很短，且过期后平台不保证还能申请到新的。
// 如果只把 URL 存下来晚点再取，大概率拿到 403。
//
// 参考实现：refs/MaiBot-QQ-Adapter/plugin.py 的 _download_attachment / _validate_media_url。

const (
	// maxInboundMediaBytes 是单个附件的上限，与插件一致（20 MiB）。
	maxInboundMediaBytes = 20 * 1024 * 1024

	// inboundMediaTimeout 是单次下载超时。
	// 图片通常几百 KB，给 20 秒足够；太长会拖住网关读取循环。
	inboundMediaTimeout = 20 * time.Second
)

// 受信任的 QQ 媒体域名。
//
// 为什么要白名单：入站 URL 来自外部消息，如果模型或注入方能让它指向内网地址，
// 就会变成一次 SSRF。参考实现（plugin.py:_validate_media_url）也是这么做的。
var (
	trustedMediaHosts = map[string]struct{}{
		"grouppro.grouppro.qq.com": {},
	}
	trustedMediaSuffixes = []string{
		"nt.qq.com",
		"nt.qq.com.cn",
		// ugcimg.cn 是 1.4.8 新增的第三个域（plugin.py:60 的
		// TRUSTED_QQ_MEDIA_HOST_SUFFIXES）。漏了它的后果是
		// 「命中 *.ugcimg.cn 的附件被白名单拒绝」→ 清 URL →
		// 模型与 WebUI 都只看到一个空图块，而日志里只有一条 warn。
		"ugcimg.cn",
	}
)

// mediaHTTPClient 专用于下载入站附件。
//
// 不复用 Client.http（那个带 Authorization 头且超时 30 秒）：
// 附件下载不该带 QQ 的 access token，也不该发到非 QQ 域名上。
var mediaHTTPClient = &http.Client{
	Timeout: inboundMediaTimeout,
	// 不跟随重定向：受信任域名不该往回跳，跳了就说明有问题。
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// validateMediaURL 检查附件地址是否可以安全下载。
func validateMediaURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("附件地址为空")
	}
	if len(raw) > 4096 {
		return fmt.Errorf("附件地址过长")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("附件地址包含控制字符")
		}
	}

	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("附件地址格式无效: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("附件地址必须是 https，实际 %q", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("附件地址不能包含用户凭据")
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("附件地址端口必须是 443，实际 %q", port)
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fmt.Errorf("附件地址缺少主机名")
	}
	if _, ok := trustedMediaHosts[host]; ok {
		return nil
	}
	for _, suffix := range trustedMediaSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return nil
		}
	}
	return fmt.Errorf("附件地址不属于受信任的 QQ 媒体域名: %q", host)
}

// downloadMedia 下载一个入站附件。
//
// 失败返回 error，由调用方决定降级方式（保留占位段即可，不要让整条消息丢失）。
func downloadMedia(ctx context.Context, rawURL string) ([]byte, error) {
	if err := validateMediaURL(rawURL); err != nil {
		return nil, err
	}

	dctx, cancel := context.WithTimeout(ctx, inboundMediaTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := mediaHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载附件失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("附件地址返回重定向: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("附件下载失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxInboundMediaBytes {
		return nil, fmt.Errorf("附件大小 %d 超过上限 %d", resp.ContentLength, maxInboundMediaBytes)
	}

	// 多读 1 字节，用来判断是否超限 —— 只信 Content-Length 不够，
	// 服务端可以不返回它，也可以给个假值。
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInboundMediaBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取附件失败: %w", err)
	}
	if len(data) > maxInboundMediaBytes {
		return nil, fmt.Errorf("附件超过 %d 字节上限", maxInboundMediaBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("附件内容为空")
	}
	return data, nil
}

// hydrateInboundMedia 下载消息里的图片/表情/语音/文件段，把二进制填进去。
//
// 为什么要填二进制而不是留 URL：
//   - URL 会过期，后面 attach_pic 想复用就取不到了
//   - 多模态请求需要 base64，本地有二进制才发得出去
//   - 语音的原始音频如果不当场下，将来接 ASR/TTS 时历史语音全废
//
// # 下载失败的降级形态（对齐参考实现 plugin.py:1187-1189、1207-1211）
//
// 参考实现在下载失败时**把段换成纯文本**：
//
//	segments.append({"type": "text", "data": "[表情]" if is_emoji else "[图片]"})
//	...
//	elif transcript:
//	    segments.append({"type": "text", "data": transcript})
//	else:
//	    segments.append({"type": "file", "data": ...})
//
// 即下游永远不会看到「没有二进制的 image 段」。我们原来保留原段只清 URL，
// 后果是三处静默错位：
//   - agent/prompt.go 跳过它（模型看到「用户发了个空图」）
//   - web/api.go 仍标 HasMedia=true 但无 Src（WebUI 一个加载不出来的占位）
//   - agent/runtime.go 的 pickImageBinary 取不到东西
//
// 现在按原类型换成纯文本占位：`[图片]` / `[表情包]` / `[语音]` / `[文件：x]`。
func hydrateInboundMedia(ctx context.Context, msg *domain.Message, log logger) {
	if msg == nil || len(msg.Segments) == 0 {
		return
	}

	changed := false
	for i := range msg.Segments {
		seg := &msg.Segments[i]
		if !isDownloadableSegment(seg.Type) {
			continue
		}
		if len(seg.Binary) > 0 || seg.URL == "" {
			continue
		}

		data, err := downloadMedia(ctx, seg.URL)
		if err != nil {
			log.Warn("入站媒体下载失败，降级为文本占位",
				"msg_id", msg.MessageID,
				"kind", string(seg.Type),
				"host", safeURLHost(seg.URL),
				"err", err,
			)
			// 换成纯文本段：不留下一个「没有二进制的图片段」。
			// URL 也不留 —— 它有时效，留着只会误导后续逻辑。
			*seg = domain.Text(failedSegmentPlaceholder(*seg))
			changed = true
			continue
		}
		seg.Binary = data
		normalizeSegmentMime(seg, data)
		// 同时记下内容哈希：二进制不落库，但 WebUI 要靠这个 hash
		// 回查 data/emoji 里的文件，才能把图片/表情直接显示出来
		// 而不是一个「[表情]」占位字。
		//
		// 必须用 sha256，与 emoji.Manager.Collect 落盘用的哈希一致，
		// 否则算出来的 key 对不上库里记录。
		seg.Hash = domain.HashHex(data)
		// 下载成功也清掉 URL：后续链路一律用二进制，避免有人误用过期地址。
		seg.URL = ""
	}

	// 段被换过类型后正文要重算：BuildPlainText 是按段类型渲染的，
	// 原来的 image 段会渲染成 [图片]，换成 text 段后内容来自 Text 字段。
	// 不重算的话 msg.PlainText 会停在「有图」的旧结论上。
	if changed {
		msg.PlainText = domain.BuildPlainText(msg.Segments)
	}
}

// failedSegmentPlaceholder 返回下载失败时要替换成的占位文本。
//
// 文案对齐参考实现与 domain.BuildPlainText 既有渲染：
//   - image → `[图片]`
//   - emoji → `[表情包]`（BuildPlainText 对 SegmentEmoji 用的就是这个）
//   - voice → 有转写就用转写，没有才 `[语音]`
//   - 其它 → `[文件：名]`
func failedSegmentPlaceholder(seg domain.Segment) string {
	switch seg.Type {
	case domain.SegmentImage:
		return "[图片]"
	case domain.SegmentEmoji:
		return "[表情包]"
	case domain.SegmentVoice:
		// 转写文字本来就在 Text 里（codec 写入 "[语音: xxx]"）。
		// 它是语音唯一留下的信息量，不能因为音频下载失败就一起丢。
		if t := strings.TrimSpace(seg.Text); t != "" {
			return t
		}
		return "[语音]"
	default:
		if t := strings.TrimSpace(seg.Text); t != "" {
			return t
		}
		return "[文件]"
	}
}

// isDownloadableSegment 判断某种消息段要不要在入站时立刻下载。
//
// 语音必须下载，这一条曾经漏过，后果很严重：
// media.go 早期只处理 image / emoji，语音段只有 URL 从不下载，
// 于是「原始音频 100% 丢弃」。参考实现 plugin.py:1192-1212 的做法是
// 转写文本与原始音频同时保留（注释：「QQ 的转写随原音传递，避免重复识别」），
// 下载失败时降级顺序是 voice（带音频）→ text（只有转写）→ file（什么都没有）。
//
// 我们不做 TTS，所以出站语音没有；但入站原始音频必须留 ——
// 不留的话，将来接 ASR 时历史语音全部无从回补。
//
// 文件段暂不下载：QQ 的文件可能是几十 MB，入站全下会拖住网关事件循环。
// 参考实现也只在需要时才取（file_url 走 _download_outbound_file）。
func isDownloadableSegment(t domain.SegmentType) bool {
	switch t {
	case domain.SegmentImage, domain.SegmentEmoji, domain.SegmentVoice:
		return true
	default:
		return false
	}
}

// normalizeSegmentMime 按文件头修正消息段的 MIME。
//
// 为什么必须覆盖而不是只补空值：QQ 的 attachments[].content_type
// 经常是 application/octet-stream，或者与实际内容不符。
// 只补空值的后果是表情包落盘时用了错的扩展名（全变成 .png），
// 之后 WebUI 预览与 VLM 上传都会对不上，而且不报任何错误。
//
// 嗅探不出具体类型时（application/octet-stream）保留原声明：
// 至少比一个「啥也不是」的类型有用。
func normalizeSegmentMime(seg *domain.Segment, data []byte) {
	if seg == nil || len(data) == 0 {
		return
	}
	if detected := http.DetectContentType(data); detected != "" && detected != "application/octet-stream" {
		seg.MimeType = detected
	}
}

// logger 是 hydrateInboundMedia 需要的最小日志能力。
// 用接口而不是直接依赖 logx，测试里能塞个空实现。
type logger interface {
	Warn(msg string, kv ...any)
}

// safeURLHost 提取主机名用于日志，不回显查询参数（签名在 query 里）。
func safeURLHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<无效>"
	}
	return u.Hostname()
}
