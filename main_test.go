/*
 * Copyright (C) 2022-2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 */

package main

import (
	"errors"
	"net/http"
	"testing"
)

// TestHandleListenErr_ServerClosedIsNotFatal 验证 graceful shutdown 时
// http.ErrServerClosed 应被视为非致命错误，返回 nil。
func TestHandleListenErr_ServerClosedIsNotFatal(t *testing.T) {
	if got := handleListenErr(http.ErrServerClosed); got != nil {
		t.Errorf("handleListenErr(http.ErrServerClosed) = %v, want nil", got)
	}
}

// TestHandleListenErr_BindErrorIsFatal 验证真实的 bind 错误（如端口被占）
// 应被视为致命错误返回非 nil，使调用方退出进程。
func TestHandleListenErr_BindErrorIsFatal(t *testing.T) {
	bindErr := errors.New("listen tcp 0.0.0.0:8080: bind: address already in use")
	if got := handleListenErr(bindErr); got == nil {
		t.Errorf("handleListenErr(%v) = nil, want non-nil", bindErr)
	}
}

// TestHandleListenErr_NilIsNotFatal 验证 nil 输入返回 nil。
func TestHandleListenErr_NilIsNotFatal(t *testing.T) {
	if got := handleListenErr(nil); got != nil {
		t.Errorf("handleListenErr(nil) = %v, want nil", got)
	}
}
