package qq

// 分片上传的越界防护（docs/align/01-qq-adapter.md §2.14）。
//
// 原实现只夹了上界：
//
//	offset := (part.Index - indexBase) * blockSize
//	end := offset + blockSize
//	if offset >= len(binary) { return ... }
//	if end > len(binary) { end = len(binary) }
//	chunk := binary[offset:end]
//
// blockSize 直接来自 upload_prepare 响应（外部数据，looseInt 不拒绝极端值），
// 当 blockSize > MaxInt - offset 时 end 溢出成负数 →
// `end > len(binary)` 为假 → `binary[offset:end]` 里 end < offset →
// **panic: slice bounds out of range**。
//
// 一个 panic 会带走整个进程，触发条件却只是一个畸形响应。
// 参考实现靠 Python 切片自动截断 + `if not chunk` 报「分片超出文件范围」
// （plugin.py:2185-2188）；我们用 int64 + 双重判定达到同样效果。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// uploadRecorder 记录分片 PUT 与 upload_part_finish 的调用情况。
type uploadRecorder struct {
	mu            sync.Mutex
	partLengths   []int
	finishedParts []string
}

func (r *uploadRecorder) lengths() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.partLengths...)
}

func (r *uploadRecorder) finished() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.finishedParts...)
}

// newUploadSender 造一个 sender：
//   - upload_prepare 返回 prepareBody（其中 %s 会被替换成真实预签名地址）
//   - 分片 PUT 打到自签证书的 TLS server
//
// 返回的 recorder 用来断言切片边界。
func newUploadSender(t *testing.T, prepareBody string) (*Sender, *uploadRecorder) {
	t.Helper()

	rec := &uploadRecorder{}

	// 分片 PUT 的目标（模拟对象存储）。必须是 https：
	// uploadImage 会拒绝非 https 的预签名地址。
	presignSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.partLengths = append(rec.partLengths, int(r.ContentLength))
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(presignSrv.Close)
	presignURL := presignSrv.URL + "/part"

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/upload_prepare"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, strings.ReplaceAll(prepareBody, "PRESIGN", presignURL))

		case strings.HasSuffix(r.URL.Path, "/upload_part_finish"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec.mu.Lock()
			rec.finishedParts = append(rec.finishedParts, looseString(body["part_index"]))
			rec.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{}`)

		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"file_info":"FILEINFO"}`)

		default:
			http.NotFound(w, r)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := NewClient(srv.URL, "app", "secret")
	client.accessToken = "test-token"
	client.tokenExpires = time.Now().Add(time.Hour)
	// 预签名 PUT 打到自签证书的 TLS server；
	// 富媒体请求全部走 uploadHTTP（300 秒那份），两个都要换。
	client.http = presignSrv.Client()
	client.uploadHTTP = presignSrv.Client()

	return NewSender(client), rec
}

// TestUploadImageDoesNotPanicOnOverflowingBlockSize 是 §2.14 的核心回归。
//
// block_size 取 int 上限时 offset + blockSize 会溢出成负数。
// 改造前这里是 slice panic（直接崩测试进程，不是返回错误）。
//
// 这条测试「跑完没崩」本身就是断言 —— panic 会让整个 test binary 挂掉。
func TestUploadImageDoesNotPanicOnOverflowingBlockSize(t *testing.T) {
	const maxInt = "9223372036854775807"

	cases := []struct {
		name    string
		prepare string
	}{
		{
			name: "block_size 字符串形态且极大",
			prepare: `{"upload_id":"up1","block_size":"` + maxInt + `",` +
				`"parts":[{"index":0,"presigned_url":"PRESIGN"}]}`,
		},
		{
			name: "block_size 数字形态且极大、序号从 1 起",
			prepare: `{"upload_id":"up1","block_size":` + maxInt + `,` +
				`"parts":[{"index":1,"presigned_url":"PRESIGN"}]}`,
		},
		{
			name: "block_size 接近上限（差一点就溢出）",
			prepare: `{"upload_id":"up1","block_size":"9223372036854775000",` +
				`"parts":[{"index":0,"presigned_url":"PRESIGN"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender, rec := newUploadSender(t, tc.prepare)

			// 不 assert 错误内容：溢出后 offset 已经被夹回合法区间，
			// 正常路径与报错路径都可能出现。唯一硬要求是**不 panic**。
			_, err := sender.uploadImage(context.Background(), "/v2/groups/G1", pngBytes, "a.png")
			if err != nil {
				t.Logf("返回错误（可以接受）: %v", err)
			}
			// 任何一片的长度都不能超过文件本身（切片边界没算错的直接证据）。
			for i, n := range rec.lengths() {
				if n > len(pngBytes) {
					t.Errorf("第 %d 片长度 = %d，超过文件大小 %d", i, n, len(pngBytes))
				}
				if n <= 0 {
					t.Errorf("第 %d 片长度 = %d，空分片不该被上传", i, n)
				}
			}
		})
	}
}

// TestUploadImageRejectsOutOfRangeChunk 守「越界要返回错误而不是 panic」。
//
// 用一个不大的 blockSize、但分片序号刻意超出文件范围，
// 验证 `offset >= len(binary)` 这条判定还在（改造不能把它弄丢）。
func TestUploadImageRejectsOutOfRangeChunk(t *testing.T) {
	// block_size = 1024，第 100 片 offset = 102400 >> len(pngBytes)。
	sender, _ := newUploadSender(t, `{"upload_id":"up1","block_size":"1024","parts":[
		{"index":1,"presigned_url":"PRESIGN"},
		{"index":100,"presigned_url":"PRESIGN"}]}`)

	_, err := sender.uploadImage(context.Background(), "/v2/groups/G1", pngBytes, "a.png")
	if err == nil {
		t.Fatal("分片序号超出文件范围时应报错")
	}
	if !strings.Contains(err.Error(), "超出文件范围") {
		t.Errorf("错误信息 = %q，应说明超出文件范围", err.Error())
	}
}

// TestUploadImageRejectsEmptyBinary 守「入口就挡住空二进制」。
//
// 参考实现的切片对空内容返回空 chunk 并报错；我们必须在算 md5/sha1
// 之前挡住 —— 否则空内容会被当成「一张 0 字节的图」去上传。
func TestUploadImageRejectsEmptyBinary(t *testing.T) {
	sender, _ := newUploadSender(t, `{}`)

	_, err := sender.uploadImage(context.Background(), "/v2/groups/G1", nil, "a.png")
	if err == nil {
		t.Fatal("空二进制应报错")
	}
	if !strings.Contains(err.Error(), "为空") {
		t.Errorf("错误信息 = %q，应说明内容为空", err.Error())
	}
}

// TestUploadImageRejectsOversizedBinary 守「函数自身也守 20 MiB 上限」。
//
// Send 在调用前判过一次，但 uploadImage 是包内可复用的底层函数 ——
// 只靠调用方守边界意味着加一个新调用方就会漏掉。
func TestUploadImageRejectsOversizedBinary(t *testing.T) {
	sender, _ := newUploadSender(t, `{}`)

	huge := make([]byte, maxImageBytes+1)
	_, err := sender.uploadImage(context.Background(), "/v2/groups/G1", huge, "a.png")
	if err == nil {
		t.Fatal("超过 20 MiB 的图应报错")
	}
	if !strings.Contains(err.Error(), "超过上限") {
		t.Errorf("错误信息 = %q，应说明超过上限", err.Error())
	}
}

// TestUploadImageChunkBoundsAreClamped 守正常路径的切片边界仍然正确。
//
// 改造用的是 int64 计算，必须保证「最后一片不满」时被正确夹取 ——
// 夹错的表现是最后一片内容缺失，上传出来的图是坏的，
// 而平台那边可能只报一个含糊的「文件损坏」。
func TestUploadImageChunkBoundsAreClamped(t *testing.T) {
	// 40 字节 / block_size 16 → 三片：16 / 16 / 8。
	sender, rec := newUploadSender(t, `{"upload_id":"up1","block_size":"16","parts":[
		{"index":0,"presigned_url":"PRESIGN"},
		{"index":1,"presigned_url":"PRESIGN"},
		{"index":2,"presigned_url":"PRESIGN"}]}`)

	data := make([]byte, 40)
	for i := range data {
		data[i] = byte(i)
	}

	info, err := sender.uploadImage(context.Background(), "/v2/groups/G1", data, "a.png")
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if info != "FILEINFO" {
		t.Errorf("file_info = %q，期望 FILEINFO", info)
	}

	want := []int{16, 16, 8}
	puts := rec.lengths()
	if len(puts) != len(want) {
		t.Fatalf("分片数 = %d，期望 %d（实际 %v）", len(puts), len(want), puts)
	}
	for i := range want {
		if puts[i] != want[i] {
			t.Errorf("第 %d 片长度 = %d，期望 %d（最后一片必须被正确夹取）", i, puts[i], want[i])
		}
	}
	if finished := rec.finished(); len(finished) != 3 {
		t.Errorf("upload_part_finish 次数 = %d，期望 3（实际 %v）", len(finished), finished)
	}
}

// TestUploadImageUsesUploadClient 守 §2.8：上传请求真的走了 uploadHTTP。
//
// 端到端验 300 秒超时要真等 300 秒，所以这里换个可观测的角度：
// 把 http 换成一个必然失败的 client，uploadHTTP 保持正常 ——
// 上传仍应成功，说明它没用全局那份。
func TestUploadImageUsesUploadClient(t *testing.T) {
	sender, _ := newUploadSender(t, `{"upload_id":"up1","block_size":"1024","parts":[
		{"index":0,"presigned_url":"PRESIGN"}]}`)

	// 全局 client 指向不可达地址：只要上传路径用了它，测试必然失败。
	sender.client.http = &http.Client{Timeout: time.Second}

	if _, err := sender.uploadImage(context.Background(), "/v2/groups/G1", pngBytes, "a.png"); err != nil {
		t.Fatalf("上传走错了 http.Client（应该用 uploadHTTP）: %v", err)
	}
}
