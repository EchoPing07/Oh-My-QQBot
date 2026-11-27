package llm

// 重试的错误分类。
//
// 参考实现 utils_model.py:1116-1293 把失败分成五类，只有三类会消耗重试次数：
//
//	EmptyResponseException  空回复         → 重试
//	NetworkConnectionError  网络错误       → 重试
//	RespNotOkException      仅 429 与 ≥500 → 重试；其余 4xx 立刻切模型（:1201-1253）
//	RespParseException      响应解析失败   → 重试
//	ReqAbortException       主动打断       → 原样上抛（:1280-1281）
//
// 我们原来（client.go:168-184）只要 err != nil 就重试到 max_retry，
// 于是一个配错 key 的服务商会被白打 max_retry 次、白计费 max_retry 次，
// 而正确答案在第一次 401 就已经给出了。

import (
	"errors"
	"io"
	"net"
	"syscall"
)

// classifyError 判断一次失败是否值得重试。
//
// 返回 true 表示「换个时间点重发可能成功」（429 / 5xx / 网络抖动 / 空响应 /
// 半截流 / 解析失败）；false 表示硬错误（4xx），必须立刻切下一个模型。
//
// statusCode 是显式传入的 HTTP 状态码（0 表示没拿到响应）。
// 若 err 本身是 *StatusError，两者以 err 里的状态码为准 ——
// 调用方从不同路径拿到的 info 完整度不一样，这里做统一。
func classifyError(err error, statusCode int) bool {
	if err == nil {
		return false
	}

	// 主动打断与超时都不重试：
	//   - 打断是「别再试了」（utils_model.py:1280-1281 原样上抛）
	//   - 超时是 per-attempt 的，继续重试只会把最坏耗时放大到 hard×max_retry
	if errors.Is(err, ErrAborted) || errors.Is(err, ErrTimeout) {
		return false
	}

	// 带状态码的硬错误：只有 429 与 5xx 可重试。
	if code := statusCodeOf(err); code != 0 {
		statusCode = code
	}
	if statusCode != 0 {
		if statusCode == 429 || statusCode >= 500 {
			return true
		}
		// 400 / 401 / 403 / 404 / 413 等：请求本身或凭据有问题，
		// 同一个模型重发一百次也是同一个答案。
		if statusCode >= 400 {
			return false
		}
		// 2xx（理论上不该走到这里）：不重试。
		return false
	}

	// 空响应、半截流、解析失败：参考实现全部计入重试（:1116,:1255）。
	if errors.Is(err, ErrEmptyResponse) ||
		errors.Is(err, ErrTruncatedStream) ||
		errors.Is(err, ErrParse) {
		return true
	}

	// 服务端在 body 里回了 error 对象但状态码是 200：按可重试处理，
	// 与参考把 RespNotOkException 之外的服务端错误当瞬时故障一致。
	if errors.Is(err, ErrNotOK) {
		return true
	}

	// 网络层错误：连接被拒、DNS、EOF、重置、超时类。
	// 参考 NetworkConnectionError 是明确的「可重试」（:1141）。
	if isNetworkError(err) {
		return true
	}

	// 其余（配置错误、工具装配错误等）：不重试，直接切模型。
	return false
}

// statusCodeOf 从错误链里取 HTTP 状态码，取不到返回 0。
func statusCodeOf(err error) int {
	var se *StatusError
	if errors.As(err, &se) && se != nil {
		return se.StatusCode
	}
	return 0
}

// isNetworkError 判断是否是网络层错误。
//
// 判据是「底层是不是 net.Error / syscall 连接类错误」，
// 而不是拿错误文案做字符串匹配 —— 文案随 Go 版本和平台变。
func isNetworkError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		// 流被对端中途掐断：网络问题，重试一次通常就能过。
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}
