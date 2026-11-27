package qq

import (
	"bytes"
	"context"
	"net/http"
)

// newPutRequest 构造分片上传请求。
func newPutRequest(ctx context.Context, url string, data []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(data))
	return req, nil
}
