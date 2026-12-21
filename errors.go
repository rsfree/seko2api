package main

// errors.go — 统一错误信封（火山方舟形状）与 HTTP 状态映射。
//
// 信封只有两个键：{"error":{"code":"...","message":"..."}}。
// 出口不回显上游地址 / 上游原始报文 / 上游 request_id（message 一律由本服务拼写）。

import (
	"encoding/json"
	"fmt"
	"net/http"
)

const (
	codeInvalidParameter = "InvalidParameter"
	codeAuth             = "AuthenticationError"
	codeAccessDenied     = "AccessDenied"
	codeNotFound         = "NotFound"
	codeTimeout          = "RequestTimeout"
	codeRateLimit        = "AccountRateLimitExceeded"
	codeInternal         = "InternalServiceError"
)

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func errInvalid(format string, a ...any) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: codeInvalidParameter, Message: fmt.Sprintf(format, a...)}
}

func writeAPIError(w http.ResponseWriter, e *apiError) {
	if e == nil {
		e = &apiError{Status: http.StatusInternalServerError, Code: codeInternal, Message: "internal error"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": e.Code, "message": e.Message},
	})
}

// statusCode 把 HTTP 状态映射为方舟错误码（未知一律 InternalServiceError）。
func statusCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return codeInvalidParameter
	case http.StatusUnauthorized:
		return codeAuth
	case http.StatusForbidden:
		return codeAccessDenied
	case http.StatusNotFound:
		return codeNotFound
	case http.StatusRequestTimeout:
		return codeTimeout
	case http.StatusTooManyRequests:
		return codeRateLimit
	}
	return codeInternal
}
