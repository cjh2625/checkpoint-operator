package checkpoint

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContainerdReadyCheck(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)

	if err := ContainerdReadyCheck(func(context.Context) error { return nil })(req); err != nil {
		t.Fatalf("reachable containerd: %v", err)
	}

	denied := errors.New("connect: permission denied")
	err := ContainerdReadyCheck(func(context.Context) error { return denied })(req)
	if !errors.Is(err, denied) || !strings.Contains(err.Error(), containerdSocket) {
		t.Fatalf("error must keep the cause and name the socket, got %v", err)
	}

	// 응답이 없는 containerd는 제한시간 안에 실패해야 한다.
	err = ContainerdReadyCheck(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })(req)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hanging containerd: got %v", err)
	}
}
