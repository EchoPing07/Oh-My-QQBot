package qq

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/ohmyqqbot/oh-my-qqbot/internal/domain"
	"github.com/ohmyqqbot/oh-my-qqbot/internal/logx"
)

// 官方预上传要求的 md5_10m：文件前 10002432 字节的 MD5。
const md5_10mBytes = 10002432

// maxImageBytes 是单张图片上限，与插件一致（20 MB）。
const maxImageBytes = 20 * 1024 * 1024

// 官方消息类型。取值与参考实现完全一致，不要改。
//
// 显式声明成 int 而不是无类型常量：这些值要放进 map[string]any 发给平台，
// 无类型常量入 map 后会被推成 int，而比较时若用 any(常量) 又可能推成别的
// 整数类型，导致「值明明相等却不相等」这种极难发现的 bug。
const (
	// msgTypeText 是纯文本消息。
	msgTypeText int = 0
	// msgTypeMarkdown 是 markdown 消息，@ 只能靠它渲染。
	//
	// 关键约束：markdown 消息不能携带 message_reference（引用），
	// 否则 Mac QQ / 部分手机 QQ 会把正文重复渲染一遍（引用卡片 + 纯文本）。
	// 见参考实现 plugin.py:1928 的注释。
	msgTypeMarkdown int = 2
	// msgTypeMedia 是富媒体消息（图片/语音/文件）。
	msgTypeMedia int = 7
)

// Sender 负责出站发送。
// 对应插件的 handle_qq_official_gateway / _claim_passive_fields / _upload_image。
type Sender struct {
	client  *Client
	passive *passiveTracker
	log     *logx.Logger

	// proactiveMu 保护 proactiveSeq。
	//
	// 主动消息的 msg_seq 是全局共享的一个游标，而发送发生在多个会话的
	// runtime 协程里（每个会话一个），必须加锁。
	proactiveMu sync.Mutex
	// proactiveSeq 是主动消息的 msg_seq 游标。
	//
	// 初值随机（对齐参考实现 plugin.py:167 的
	// `self._proactive_msg_seq = random.randrange(10000)`）：
	// 平台对「同一个 target + 同一个 msg_seq」可能做去重，
	// 每次进程启动都从 1 开始的话，重启后第一条主动消息
	// 与重启前那条同号，可能被静默吞掉。
	proactiveSeq int
}

// proactiveSeqMod 是主动消息 msg_seq 的回绕周期。
//
// 对齐参考实现 plugin.py:2059 的 `self._proactive_msg_seq % 10000 + 1`，
// 取值区间是 [1, 10000]。
const proactiveSeqMod = 10000

// NewSender 创建发送器。
func NewSender(client *Client) *Sender {
	return &Sender{
		client:       client,
		passive:      newPassiveTracker(),
		log:          logx.Get("qq.sender"),
		proactiveSeq: rand.Intn(proactiveSeqMod),
	}
}

// nextProactiveSeq 返回下一个主动消息序号。
//
// 对应参考实现 plugin.py:2057-2060 的 _proactive_fields：
//
//	self._proactive_msg_seq = self._proactive_msg_seq % 10000 + 1
//	return {"msg_seq": self._proactive_msg_seq}
//
// 为什么必须递增而不是一直用 1：主动消息不携带 msg_id，
// 平台拿 msg_seq 做幂等去重。永远发 1 等于「第一条之后的主动消息
// 全被判成重复」，表现是「主动发言偶尔完全没反应」。
func (s *Sender) nextProactiveSeq() int {
	s.proactiveMu.Lock()
	defer s.proactiveMu.Unlock()
	s.proactiveSeq = s.proactiveSeq%proactiveSeqMod + 1
	return s.proactiveSeq
}

// RecordInbound 记录入站消息，开启被动回复窗口。
func (s *Sender) RecordInbound(scene, target, messageID string, at time.Time) {
	s.passive.RecordInbound(scene, target, messageID, at)
}

// Send 发送一条消息。
//
// 关键限制（来自官方 API）：
//   - 一条消息只能承载一种内容，所以文本、图片必须按顺序拆成多条
//   - 有 @ 时必须用 markdown 消息（msg_type=2），否则 <@openid> 显示成代码原文
//   - 每条发送各自占用一个被动回复序号
//
// passiveTo 与 quote 是两个**正交**的东西，不能合并成一个参数：
//   - passiveTo 选的是「占哪条入站消息的被动回复额度」，
//     目标永远是触发本轮的那条；
//   - quote 是引用卡片，目标可以是任意一条历史消息，
//     而且必须走 REFIDX_ 形态（见 domain.Reference 的说明）。
//
// 之前只有一个 replyTo 参数，它同时被两件事使用，结果是谁也没能真正生效：
// 引用段在 splitOutbound 里被直接 continue 丢掉，发送请求里从来没有
// message_reference。
func (s *Sender) Send(ctx context.Context, scene, target string, segments []domain.Segment, passiveTo string, quote domain.Reference) (domain.SendResult, error) {
	parts, err := splitOutbound(segments)
	if err != nil {
		return domain.SendResult{}, err
	}
	if len(parts) == 0 {
		return domain.SendResult{}, fmt.Errorf("出站消息为空")
	}

	basePath := fmt.Sprintf("/v2/groups/%s", target)
	if scene != "group" {
		basePath = fmt.Sprintf("/v2/users/%s", target)
	}

	var result domain.SendResult
	for i, part := range parts {
		var body map[string]any

		if part.isMedia {
			if len(part.binary) > maxImageBytes {
				return domain.SendResult{}, fmt.Errorf("图片大小 %d 超过上限 %d", len(part.binary), maxImageBytes)
			}
			fileInfo, err := s.uploadImage(ctx, basePath, part.binary, part.fileName)
			if err != nil {
				return domain.SendResult{}, err
			}
			body = map[string]any{
				"msg_type": msgTypeMedia,
				"media":    map[string]any{"file_info": fileInfo},
			}
		} else {
			body = part.body
		}

		// 引用只在首条上挂。
		//
		// 与正文分段一致：一条回复被切成多段时，引用卡片挂在第一段上
		// （读者先看到「在回谁」），后续分段重复挂会让客户端出现
		// 好几个指向同一条消息的引用块。
		//
		// 参考实现同理：uni_message_sender.py 的 ReplyComponent 是
		// insert(0, ...)，只插入一次，不按分段重复。
		//
		// 但 msg_type=2 的 markdown 消息（带 @ 的那种）不能挂引用。
		// 参考实现 plugin.py:1928 的原文注释：
		//   「msg_type=2 的 markdown（含 @ 段）携带引用会在 Mac QQ / 部分手机 QQ
		//     重复渲染正文（卡片 + 纯文本），因此 markdown 不挂引用，文本/图片照常」
		// 判定条件就是 supports_reference = body.get("msg_type") != 2。
		//
		// 我们第一版漏了这条，于是「@ + 引用」的回复在 Mac QQ 上会看到
		// 正文出现两遍：一次在引用卡片里，一次在正文里。
		// supportsReference 判断这条消息能不能挂引用。
		//
		// body["msg_type"] 是 any，里面可能是 int / int64 / float64 / 字符串
		// （取决于谁写进去的、有没有经过 JSON 往返）。直接和常量比较时，
		// 不同类型的整数永远不相等 —— 表现是「值明明是 2 却判定支持引用」，
		// 于是 markdown 又挂上了引用，双渲染问题复发。
		// 统一走 codec.go 里已有的 looseInt 归一化后再比。
		supportsReference := looseInt(body["msg_type"]) != msgTypeMarkdown
		if i == 0 && supportsReference && !quote.IsZero() {
			body["message_reference"] = map[string]any{"message_id": quote.RefIdx}
		}

		// 占用被动回复额度；拿不到就走主动消息。
		//
		// 注意这里用的是 passiveTo，不是 quote.RefIdx：前者是「占谁的额度」，
		// 后者是「引用谁」。两者指向两条不同的消息，且键空间不同。
		//
		// 对齐参考实现 plugin.py:1941-1943：
		//
		//	passive_fields = await self._claim_passive_fields(scene, route_target, reply_to)
		//	if not passive_fields:
		//	    passive_fields = self._proactive_fields()
		//
		// 即：**没有被动额度时降级为主动消息，而不是放弃发送、也不是
		// 借用别的消息的 msg_id**。主动消息不带 msg_id（没有可回复的锚点），
		// 但必须带一个递增的 msg_seq，否则平台按 msg_seq=1 去重把它吞掉。
		if msgID, seq, ok := s.passive.Claim(scene, target, passiveTo); ok {
			body["msg_id"] = msgID
			body["msg_seq"] = seq
		} else {
			body["msg_seq"] = s.nextProactiveSeq()
			s.log.Debug("无被动回复额度，改发主动消息",
				"scene", scene, "target", target, "passive_to", passiveTo)
		}

		var resp struct {
			ID      string `json:"id"`
			ExtInfo struct {
				RefIdx string `json:"ref_idx"`
			} `json:"ext_info"`
		}
		if err := s.client.do(ctx, "POST", basePath+"/messages", body, &resp); err != nil {
			if len(result.MessageIDs) > 0 {
				return result, fmt.Errorf("已发送 %d 条后失败: %w", len(result.MessageIDs), err)
			}
			return domain.SendResult{}, err
		}
		if resp.ID == "" {
			return domain.SendResult{}, fmt.Errorf("QQ 发送失败: 响应缺少消息 ID")
		}
		result.MessageIDs = append(result.MessageIDs, resp.ID)
		// 响应里的 ref_idx 是「刚发出的这条消息自己的引用索引」，
		// 机器人下轮引用自己这句话时靠它。不记下来的话，
		// 引用自己的发言永远会落空（见 AGENTS 第 183 条）。
		result.RefIdxs = append(result.RefIdxs, strings.TrimSpace(resp.ExtInfo.RefIdx))
	}

	return result, nil
}

// outboundPart 是一个待发送的部分。
type outboundPart struct {
	isMedia bool
	body    map[string]any

	binary   []byte
	fileName string
}

// splitOutbound 按原顺序把消息段切分成待发送的部分。
//
// 规则（照抄插件版 encode_message）：
//   - 连续的文本/@ 段合并为一个 body；含 @ 时用 markdown，否则纯文本
//   - 每个图片/表情段单独成为一个 media 部分
//   - reply 段跳过（引用由 msg_id 表达）
//   - 不支持的段类型直接报错，不静默丢弃
//
// # 为什么改成返回错误
//
// 参考实现 codec.py:511-512 对不认识的段是 raise：
//
//	raise ValueError(f"出站暂不支持 {segment.get('type')} 消息段，...")
//
// 图片段没有二进制或格式认不出也是 raise（codec.py:601-609）。
// 我们原来是 continue —— 后果是「回复里说要发图，然后什么都没发」，
// 而调用方拿到的是发送成功。静默丢弃比报错难查得多：
// 日志里一行异常都没有，只能靠用户反馈「你没发图」。
//
// 注意内部/agent 侧对错误的处理已经就位：正文通常已先发出去了，
// 附件失败只记日志（agent/runtime.go 的「正文已发出、附件失败只记日志」），
// 所以报错不会让一条已经送达的回复变成失败。
func splitOutbound(segments []domain.Segment) ([]outboundPart, error) {
	var (
		out         []outboundPart
		textBuf     strings.Builder
		useMarkdown bool
	)

	flushText := func() {
		text := strings.TrimSpace(textBuf.String())
		if text == "" {
			textBuf.Reset()
			useMarkdown = false
			return
		}
		var body map[string]any
		if useMarkdown {
			body = map[string]any{
				"msg_type": msgTypeMarkdown,
				"markdown": map[string]any{"content": text},
			}
		} else {
			body = map[string]any{
				"msg_type": msgTypeText,
				"content":  text,
			}
		}
		out = append(out, outboundPart{body: body})
		textBuf.Reset()
		useMarkdown = false
	}

	for _, seg := range segments {
		switch seg.Type {
		case domain.SegmentReply:
			// 引用不靠正文表达：QQ 侧是请求体顶层的 message_reference，
			// 由 Send 用 quote 参数写入（见 Sender.Send 的说明）。
			//
			// 参考实现也是这里跳过：refs/MaiBot-QQ-Adapter/codec.py
			// 的 encode_message 对 ReplyComponent 直接 continue，
			// 只靠被动回复的 msg_id。但我们把 message_reference 补上了，
			// 因为实测平台确实支持，而且只靠 msg_id 无法引用
			// 「更早的消息」或「机器人自己说过的话」。
			continue

		case domain.SegmentAt:
			// 实测（2026-09-30）：<@openid> 与 <qqbot-at-user /> 在纯文本消息里都显示成代码原文，
			// 只有 markdown 消息中的 <qqbot-at-user id="openid" /> 能渲染为真正的 @。
			if seg.UserID != "" && !isAllDigits(seg.UserID) {
				textBuf.WriteString(fmt.Sprintf(`<qqbot-at-user id="%s" /> `, seg.UserID))
				useMarkdown = true
			} else if seg.UserName != "" {
				// 纯数字是未绑定 OpenID 的 QQ 号，无法 @，退化为可读 @昵称。
				textBuf.WriteString("@" + seg.UserName + " ")
			}

		case domain.SegmentImage, domain.SegmentEmoji:
			flushText()
			// 对齐参考实现 codec.py:601-609：缺二进制、认不出格式都是 raise，
			// 文案也照抄（「出站<类型>段缺少二进制数据」/「不是可识别的图片格式」）。
			if len(seg.Binary) == 0 {
				return nil, fmt.Errorf("出站%s段缺少二进制数据", segmentTypeLabel(seg.Type))
			}
			ext := detectImageExt(seg.Binary)
			if ext == "" {
				return nil, fmt.Errorf("出站%s段不是可识别的图片格式", segmentTypeLabel(seg.Type))
			}
			name := seg.URL
			if name == "" {
				sum := sha1.Sum(seg.Binary)
				name = hex.EncodeToString(sum[:])
			}
			out = append(out, outboundPart{
				isMedia:  true,
				binary:   seg.Binary,
				fileName: fmt.Sprintf("%s.%s", sanitizeFileName(name), ext),
			})

		case domain.SegmentText:
			textBuf.WriteString(seg.Text)

		case domain.SegmentVoice, domain.SegmentFile, domain.SegmentForward:
			// 出站语音依赖 TTS（既定不做），文件/视频没有产品入口（AGENTS 第 50 条）。
			// 以前这里 continue，改成报错以对齐参考实现 codec.py:511-512 ——
			// 「明确不支持」要让人看见，而不是变成一条静默少发的内容。
			return nil, fmt.Errorf("出站暂不支持 %s 消息段，仅支持文本、@、图片与表情",
				segmentTypeLabel(seg.Type))

		default:
			// 未知类型同样报错：将来 domain 加新段类型时，
			// 写发送层的人会立刻看到错误，而不是「消息发出去了但少一段」。
			return nil, fmt.Errorf("出站暂不支持 %q 消息段，仅支持文本、@、图片与表情",
				string(seg.Type))
		}
	}
	flushText()

	return out, nil
}

// segmentTypeLabel 把段类型翻成参考实现里用的中文说法。
//
// 参考实现的报错文案是「出站暂不支持 {type} 消息段」，那里的 type 是
// python 的 image/emoji/voice/file/forward。我们按同样的词形给出，
// 这样对着参考实现排查时能一一对上。
func segmentTypeLabel(t domain.SegmentType) string {
	switch t {
	case domain.SegmentImage:
		return "image"
	case domain.SegmentEmoji:
		return "emoji"
	case domain.SegmentVoice:
		return "voice"
	case domain.SegmentFile:
		return "file"
	case domain.SegmentForward:
		return "forward"
	default:
		return string(t)
	}
}

// uploadImage 按官方分片上传流程上传图片，返回用于 msg_type=7 的 file_info。
//
// 流程：upload_prepare 取预签名分片 URL → 逐片 PUT 并 upload_part_finish
// → 携带 upload_id 调用 files 合并。
//
// 全部分片请求走 300 秒超时（client.doUpload / uploadHTTP），
// 对齐参考实现 plugin.py:57-58 的「富媒体上传独立超时」。
func (s *Sender) uploadImage(ctx context.Context, basePath string, binary []byte, fileName string) (string, error) {
	// 函数自身也守一次大小边界。
	//
	// Send 在调用前已经判过一次，但 uploadImage 是包内可复用的底层函数，
	// 只靠调用方守边界意味着加一个新调用方就会漏掉 ——
	// 参考实现 py 侧切片对越界是静默截断，我们这边越界直接 panic。
	if len(binary) == 0 {
		return "", fmt.Errorf("图片内容为空，无法上传")
	}
	if len(binary) > maxImageBytes {
		return "", fmt.Errorf("图片大小 %d 超过上限 %d", len(binary), maxImageBytes)
	}

	md5Full := md5.Sum(binary)
	sha1Full := sha1.Sum(binary)

	cut := len(binary)
	if cut > md5_10mBytes {
		cut = md5_10mBytes
	}
	md5_10m := md5.Sum(binary[:cut])

	// 预上传响应里 block_size / index 的类型不稳定：
	// 实测 QQ 会把它们下发成**字符串**，此时直接反序列化到 int 会报
	//
	//	json: cannot unmarshal string into Go struct field .block_size of type int
	//
	// 后果是表情包与图片**根本发不出去** —— 日志里只有一句「图片预上传失败」，
	// 表现为「机器人一直说要发表情，但从没发出来过」。
	// 参考实现写的是 int(prepare.get("block_size") or 0)，两种类型都吃。
	//
	// 与 attachmentRef 用 parseAttachments 是同一个教训：
	// **外部平台的字段类型不保证稳定，不要用写死类型的结构体接。**
	var rawPrepare map[string]any

	prepareBody := map[string]string{
		"file_type": "1",
		"file_size": fmt.Sprint(len(binary)),
		"file_name": fileName,
		"md5":       hex.EncodeToString(md5Full[:]),
		"sha1":      hex.EncodeToString(sha1Full[:]),
		"md5_10m":   hex.EncodeToString(md5_10m[:]),
	}
	if err := s.client.doUpload(ctx, "POST", basePath+"/upload_prepare", prepareBody, &rawPrepare); err != nil {
		return "", fmt.Errorf("图片预上传失败: %w", err)
	}

	uploadID := looseString(rawPrepare["upload_id"])
	blockSize := looseInt(rawPrepare["block_size"])

	type uploadPart struct {
		Index        int
		PresignedURL string
	}
	var parts []uploadPart
	if rawParts, ok := rawPrepare["parts"].([]any); ok {
		for _, rawPart := range rawParts {
			m, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			parts = append(parts, uploadPart{
				Index:        looseInt(m["index"]),
				PresignedURL: looseString(m["presigned_url"]),
			})
		}
	}

	if uploadID == "" || blockSize <= 0 || len(parts) == 0 {
		return "", fmt.Errorf("QQ 图片预上传响应缺少 upload_id、block_size 或 parts")
	}

	// 文档写分片序号从 0 开始，实测（2026-09-30）返回从 1 开始，按实际最小序号计算偏移。
	indexBase := parts[0].Index
	for _, p := range parts {
		if p.Index < indexBase {
			indexBase = p.Index
		}
	}
	if indexBase != 0 && indexBase != 1 {
		return "", fmt.Errorf("QQ 图片预上传返回的分片序号起点无效: %d", indexBase)
	}

	for _, part := range parts {
		if !strings.HasPrefix(part.PresignedURL, "https://") {
			return "", fmt.Errorf("QQ 图片分片 %d 的预签名地址无效", part.Index)
		}

		// offset / end 用 int64 算。
		//
		// 原来用 int：`end := offset + blockSize` 只夹了上界，
		// 当 blockSize 大到使 end 溢出成负数时（looseInt 不拒绝极端值，
		// 而 blockSize 直接来自 upload_prepare 响应，是外部数据），
		// `end > len(binary)` 为假 → `binary[offset:end]` 里 end < offset
		// → **panic: slice bounds out of range**，一个畸形响应带走整个进程。
		// 参考实现（plugin.py:2185-2188）靠 Python 切片自动截断 + `if not chunk`
		// 报「分片超出文件范围」，我们用 int64 + 双重判定达到同样效果。
		offset := int64(part.Index-indexBase) * int64(blockSize)
		end := offset + int64(blockSize)
		if offset < 0 || offset >= int64(len(binary)) {
			return "", fmt.Errorf("QQ 图片分片 %d 超出文件范围", part.Index)
		}
		if end > int64(len(binary)) {
			end = int64(len(binary))
		}
		// 第二个判定同时兜住「溢出成负」与「夹取后仍不合法」两种情况。
		if end <= offset {
			return "", fmt.Errorf("QQ 图片分片 %d 超出文件范围", part.Index)
		}
		chunk := binary[offset:end]

		// 预签名 URL 自带鉴权，不能携带 QQBot Authorization 头。
		if err := s.putPresigned(ctx, part.PresignedURL, chunk); err != nil {
			return "", fmt.Errorf("QQ 图片分片 %d 上传失败: %w", part.Index, err)
		}

		chunkMD5 := md5.Sum(chunk)
		finishBody := map[string]string{
			"upload_id":  uploadID,
			"part_index": fmt.Sprint(part.Index),
			"block_size": fmt.Sprint(len(chunk)),
			"md5":        hex.EncodeToString(chunkMD5[:]),
		}
		if err := s.client.doUpload(ctx, "POST", basePath+"/upload_part_finish", finishBody, nil); err != nil {
			return "", fmt.Errorf("QQ 图片分片 %d 确认失败: %w", part.Index, err)
		}
	}

	var filesResp struct {
		FileInfo string `json:"file_info"`
	}
	filesBody := map[string]any{
		"file_type":    1,
		"srv_send_msg": false,
		"file_name":    fileName,
		"upload_id":    uploadID,
	}
	if err := s.client.doUpload(ctx, "POST", basePath+"/files", filesBody, &filesResp); err != nil {
		return "", fmt.Errorf("QQ 图片合并失败: %w", err)
	}
	if filesResp.FileInfo == "" {
		return "", fmt.Errorf("QQ 图片上传响应缺少 file_info")
	}
	return filesResp.FileInfo, nil
}

// putPresigned 上传一个分片到预签名地址。
//
// 走 uploadHTTP（300 秒）：单个 5 MiB 分片在慢上行链路上
// 用 30 秒大概率超时，而超时后整条发送就失败了。
func (s *Sender) putPresigned(ctx context.Context, url string, data []byte) error {
	req, err := newPutRequest(ctx, url, data)
	if err != nil {
		return err
	}
	resp, err := s.client.uploadHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// detectImageExt 按文件头识别官方富媒体支持的图片格式。
func detectImageExt(b []byte) string {
	switch {
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "jpg"
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "png"
	case len(b) >= 6 && (string(b[:6]) == "GIF87a" || string(b[:6]) == "GIF89a"):
		return "gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	case len(b) >= 2 && b[0] == 'B' && b[1] == 'M':
		return "bmp"
	}
	return ""
}

func sanitizeFileName(name string) string {
	// 只保留安全字符，避免上传文件名带路径或特殊符号。
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		out = "image"
	}
	return out
}
