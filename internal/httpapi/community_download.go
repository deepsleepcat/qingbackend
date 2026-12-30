package httpapi

import (
	"net/http"
	"github.com/gin-gonic/gin"
)

// 发送前持久化下载事件。连接在开始交付后断开仍算一次；条件命中不计数。
type communityDownloadWriter struct {
	gin.ResponseWriter
	record func() error
	recorded bool
	failed bool
}

func (w *communityDownloadWriter) WriteHeader(code int) {
	if (code == http.StatusOK || code == http.StatusPartialContent) && !w.recorded {
		w.recorded = true
		if err := w.record(); err != nil {
			w.failed = true
			w.Header().Del("Content-Disposition")
			w.Header().Del("Content-Length")
			w.Header().Del("Content-Range")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.ResponseWriter.WriteHeader(http.StatusInternalServerError)
			_, _ = w.ResponseWriter.Write([]byte(`{"success":false,"message":"下载记录保存失败"}`))
			return
		}
	}
	if !w.failed { w.ResponseWriter.WriteHeader(code) }
}

func (w *communityDownloadWriter) Write(data []byte) (int, error) {
	if !w.recorded && !w.Written() { w.WriteHeader(http.StatusOK) }
	if w.failed { return len(data), nil }
	return w.ResponseWriter.Write(data)
}
