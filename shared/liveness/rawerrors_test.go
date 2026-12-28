package liveness

import (
	"errors"
	"fmt"
	"testing"
)

// TestErrorKindOf 分类必须能从任意深度的包装链（fmt.Errorf %w）里读出来：
// 生产路径上错误会被 fetchEgress 用「正向失败: %v；隧道失败: %v」拼过一层，
// 丢失分类就等于这个改造没做。
func TestErrorKindOf(t *testing.T) {
	reject := echoRejectErr("回显站返回 HTTP %d", 429)
	if got := ErrorKindOf(reject); got != ErrKindEchoReject {
		t.Fatalf("裸错误分类 = %v, want echo-reject", got)
	}
	wrapped := fmt.Errorf("正向失败: %w", reject)
	if got := ErrorKindOf(wrapped); got != ErrKindEchoReject {
		t.Fatalf("%%w 包装后分类 = %v, want echo-reject（分类必须穿透包装）", got)
	}
	if got := ErrorKindOf(errors.New("some other")); got != ErrKindUnspecified {
		t.Fatalf("普通错误分类 = %v, want unspecified", got)
	}
	if got := ErrorKindOf(connectErr("dial tcp: timeout")); got != ErrKindConnect {
		t.Fatalf("连接类错误分类 = %v, want connect", got)
	}
}

// TestErrorKindString 分类名要稳定可读（写进日志与统计）。
func TestErrorKindString(t *testing.T) {
	cases := map[ErrorKind]string{
		ErrKindConnect:     "connect",
		ErrKindEchoReject:  "echo-reject",
		ErrKindUnspecified: "unspecified",
	}
	for k, want := range cases {
		if k.String() != want {
			t.Errorf("%d.String() = %q, want %q", k, k.String(), want)
		}
	}
}
