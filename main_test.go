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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/ini.v1"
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

// TestCheckRsaKeyFile_BadPem 验证私钥文件内容不是有效 PEM 时，
// checkRsaKeyFile 必须返回 error 而非 panic（pem.Decode 返回 nil 解引用）。
// 修复前：函数内部直接 log.Fatal 或在 nil 上 panic。
// 修复后：返回描述性 error，由 main 决定 log.Fatal。
func TestCheckRsaKeyFile_BadPem(t *testing.T) {
	cases := []struct {
		name    string
		content []byte
	}{
		{"empty", []byte{}},
		{"plain_text", []byte("not a pem")},
		{"truncated", []byte("-----BEGIN PRIVATE KEY-----\nQUFB")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			privPath := filepath.Join(tmpDir, "private.pem")
			pubPath := filepath.Join(tmpDir, "public.pem")
			if err := os.WriteFile(privPath, tc.content, 0600); err != nil {
				t.Fatalf("setup write priv: %v", err)
			}
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("checkRsaKeyFile panicked on bad PEM: %v", r)
				}
			}()
			err := checkRsaKeyFile(privPath, pubPath)
			if err == nil {
				t.Fatalf("checkRsaKeyFile with bad PEM = nil, want error")
			}
		})
	}
}

// TestConfigExampleSmtpTemplatesPreserveURLFragment is a regression guard for
// a subtle quoting bug in config_example.ini. The bundled register / reset
// email templates contain URL fragments like:
//
//	http://localhost:8080/profile/#emailVerifyToken={{.AccessToken}}
//
// If those template literals are wrapped in double-quotes, go-ini treats `#`
// inside the value as the start of an inline comment and silently truncates
// the value at the first `#`. The resulting "template" stops at
// `http://localhost:8080/profile/` with no `{{.AccessToken}}` substitution
// site, so every verification link the server mails out is a dead link with
// no token. The fix is to use backtick raw-string quoting (which go-ini does
// preserve as-is).
//
// This test loads the file the project actually ships with and asserts the
// full template — including the `#` fragment, the `{{.AccessToken}}` action,
// and the closing `</pre>` — survives parsing.
func TestConfigExampleSmtpTemplatesPreserveURLFragment(t *testing.T) {
	cfg, err := ini.Load("config_example.ini")
	if err != nil {
		t.Fatalf("load config_example.ini: %v", err)
	}
	smtp := cfg.Section("smtp")

	cases := []struct {
		key  string
		want []string
	}{
		{
			key: "register_template",
			want: []string{
				"#emailVerifyToken=",
				"{{.AccessToken}}",
				"</pre>",
			},
		},
		{
			key: "reset_password_template",
			want: []string{
				"#passwordResetToken=",
				"{{.AccessToken}}",
				"</pre>",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			got := smtp.Key(tc.key).String()
			for _, fragment := range tc.want {
				if !strings.Contains(got, fragment) {
					t.Errorf("smtp.%s does not contain %q after INI parse — likely truncated at '#' by double-quote wrapping; got=%q",
						tc.key, fragment, got)
				}
			}
		})
	}
}

// TestCheckRsaKeyFile_GeneratesWhenMissing 验证当私钥文件不存在时，
// 函数会生成新的 RSA 密钥对并不返回错误（健康路径回归保护）。
func TestCheckRsaKeyFile_GeneratesWhenMissing(t *testing.T) {
	tmpDir := t.TempDir()
	privPath := filepath.Join(tmpDir, "private.pem")
	pubPath := filepath.Join(tmpDir, "public.pem")
	if err := checkRsaKeyFile(privPath, pubPath); err != nil {
		t.Fatalf("checkRsaKeyFile(missing files) = %v, want nil", err)
	}
	if _, err := os.Stat(privPath); err != nil {
		t.Errorf("private key not created: %v", err)
	}
	if _, err := os.Stat(pubPath); err != nil {
		t.Errorf("public key not created: %v", err)
	}
}
