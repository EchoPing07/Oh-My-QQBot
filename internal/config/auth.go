package config

// 本文件放「provider 鉴权配置如何变成 HTTP 请求」的公共实现。
//
// 此前 internal/llm 与 internal/embedding 各有一份逐分支同构的 applyAuth，
// 两边只在注释上有差别 —— 单边改动（比如加一种 auth_type）就是静默失配。

import (
	"net/http"
	"time"
)

// ApplyAuth 按 provider 配置给请求附加鉴权。
//
// 对齐参考实现 openai_compat.py 的鉴权方式集合：
// none / header / query / bearer（默认）。
// header 值的拼接统一走 BuildAuthHeaderValue。
func ApplyAuth(req *http.Request, p *ProviderConfig) {
	authType := p.AuthType
	if authType == "" {
		authType = "bearer"
	}

	switch authType {
	case "none":
		return
	case "header":
		name := p.AuthHeaderName
		if name == "" {
			name = "Authorization"
		}
		req.Header.Set(name, BuildAuthHeaderValue(p.AuthHeaderPrefix, p.APIKey))
	case "query":
		name := p.AuthQueryName
		if name == "" {
			name = "api_key"
		}
		q := req.URL.Query()
		q.Set(name, p.APIKey)
		req.URL.RawQuery = q.Encode()
	default: // bearer
		req.Header.Set("Authorization", BuildAuthHeaderValue("Bearer", p.APIKey))
	}
}

// MinPositive 返回两个时长里较小且为正的那个，都为 0 时返回 0。
//
// chat 请求（任务硬超时 vs provider 超时）与 embedding 请求共用
// 同一个取法；此前两边各有一份逐字相同的私有拷贝。
func MinPositive(a, b time.Duration) time.Duration {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}
