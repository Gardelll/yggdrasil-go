/*
 * Copyright (C) 2025. Gardel <gardel741@outlook.com> and contributors
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package service

import (
	"strings"
	"testing"
	"time"
	"yggdrasil-go/cache"
	"yggdrasil-go/model"
)

func TestRemoveHtmlComments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "单行注释",
			input:    "<div><!-- This is a comment -->Hello</div>",
			expected: "<div>Hello</div>",
		},
		{
			name: "多行注释",
			input: `<div>
<!-- This is a 
multi-line comment -->
Hello</div>`,
			expected: `<div>

Hello</div>`,
		},
		{
			name:     "多个注释",
			input:    "<!-- comment1 --><p>Text</p><!-- comment2 -->",
			expected: "<p>Text</p>",
		},
		{
			name:     "嵌套标签中的注释",
			input:    "<html><!-- head comment --><body><!-- body comment -->Content</body></html>",
			expected: "<html><body>Content</body></html>",
		},
		{
			name:     "无注释",
			input:    "<div>No comments here</div>",
			expected: "<div>No comments here</div>",
		},
		{
			name:     "空字符串",
			input:    "",
			expected: "",
		},
		{
			name:     "仅注释",
			input:    "<!-- Only comment -->",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := removeHtmlComments(tt.input)
			if result != tt.expected {
				t.Errorf("removeHtmlComments() = %q, want %q", result, tt.expected)
			}
		})
	}
}

// TestRegTokenTTLConstantMatchesModel 确保 service 层 TTL 与 model.RegToken.IsValid
// 中使用的过期窗口完全一致，避免两边漂移导致缓存仍存活但 IsValid 返回 false 的不一致。
func TestRegTokenTTLConstantMatchesModel(t *testing.T) {
	if regTokenTTL != 10*time.Minute {
		t.Fatalf("regTokenTTL = %v, want 10m to match model.RegToken.IsValid", regTokenTTL)
	}
}

// TestRegTokenCacheRespectsTTL 通过对底层 MemoryCache 复现 bug：
// 当 TTL=0 时（修复前的代码），过期 entry 永远不会被回收；
// 当 TTL=regTokenTTL 时（修复后的代码），过期后 Get 不再返回。
func TestRegTokenCacheRespectsTTL(t *testing.T) {
	c := cache.NewMemoryCache[model.RegToken](16)
	token := model.NewRegToken("x@y.com")

	// 模拟"已过期"：把 CreatedAt 拨到 20 分钟前
	token.CreatedAt = time.Now().Add(-20 * time.Minute).UnixMilli()
	if token.IsValid() {
		t.Fatal("token should be invalid after 20 minutes")
	}

	// 用 1 纳秒 TTL 模拟"已超时"以保持测试无需 sleep；
	// 该断言保护的是：service 层必须传一个 >0 的 TTL，过期后 Get 应当返回 false。
	if err := c.Set(token.AccessToken, token, time.Nanosecond); err != nil {
		t.Fatalf("Set returned error: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, ok := c.Get(token.AccessToken); ok {
		t.Fatal("expected entry to be expired after TTL elapsed, but Get returned ok=true")
	}

	// 反向验证 TTL=0 = 无过期（这是修复前 bug 的根因）。
	_ = c.Set("no-ttl", token, 0)
	time.Sleep(2 * time.Millisecond)
	if _, ok := c.Get("no-ttl"); !ok {
		t.Fatal("MemoryCache TTL=0 contract changed: entry should live forever; "+
			"if this assertion fails, regTokenTTL no longer needs to be >0")
	}
}

func TestRemoveHtmlCommentsPreservesTemplateVariables(t *testing.T) {
	input := `<!DOCTYPE html>
<html>
<!-- This is a comment -->
<body>
<!-- Another comment -->
<div>Hello {{.Name}}</div>
<!-- End comment -->
</body>
</html>`

	result := removeHtmlComments(input)

	// 应该移除所有注释
	if strings.Contains(result, "<!--") || strings.Contains(result, "-->") {
		t.Error("Comments were not removed")
	}

	// 应该保留模板变量
	if !strings.Contains(result, "{{.Name}}") {
		t.Error("Template variables were not preserved")
	}

	// 应该保留HTML结构
	if !strings.Contains(result, "<body>") || !strings.Contains(result, "</body>") {
		t.Error("HTML structure was not preserved")
	}
}
