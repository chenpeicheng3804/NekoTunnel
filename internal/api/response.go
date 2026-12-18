// Package api 实现 API v1 handlers 与旧路径兼容层。
package api

import (
	"encoding/json"
	"net/http"
)

// Response 是统一响应结构。
type Response struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	Data      any    `json:"data"`
	RequestID string `json:"request_id"`
}

// 错误码。
const (
	CodeOK             = 0
	CodeBadParam       = 1001
	CodeAuthFailed     = 1002
	CodeTimestamp      = 1003
	CodeRateLimited    = 1004
	CodeRegistered     = 2001
	CodeCapacityFull   = 2002
	CodeNodeNotFound   = 2003
	CodeIPConflict     = 2004
	CodePortExhausted  = 3001
	CodeFRPUnavailable = 3002
	CodeNoProxy        = 4001
	CodeProxyExpired   = 4002
	CodeInternal       = 5001
	CodeDependency     = 5002
)

// WriteJSON 写统一 JSON 响应。
func WriteJSON(w http.ResponseWriter, status int, code int, msg string, data any, requestID string) {
	// WriteJSON 写统一 JSON 响应。
	//
	// 参数 status 是 HTTP 状态码，code 是业务错误码，msg 是提示，
	// data 是业务数据，requestID 来自请求头。
	// 先设置 Content-Type，再 WriteHeader，最后编码 Response。
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Response{
		Code: code, Message: msg, Data: data, RequestID: requestID,
	})
}

// OK 写成功响应。
func OK(w http.ResponseWriter, data any, requestID string) {
	// OK 写成功响应（HTTP 200 + code=0）。
	// data 可为 nil，此时响应中 data 为 null。
	WriteJSON(w, http.StatusOK, CodeOK, "ok", data, requestID)
}

// Fail 写失败响应。
func Fail(w http.ResponseWriter, status int, code int, msg, requestID string) {
	// Fail 写失败响应。
	// status 为 HTTP 状态码，code 为业务错误码，msg 为错误提示。
	// 不泄露内部错误细节，调用方应传安全提示。
	WriteJSON(w, status, code, msg, nil, requestID)
}

// requestID 从请求头读取或生成简单追踪 ID。
func requestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); id != "" {
		return id
	}
	return r.Header.Get("X-Request-ID")
}
