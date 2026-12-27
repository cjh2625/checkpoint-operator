package checkpoint

import (
	"context"
	"fmt"
	"net/http"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// readyTimeout은 manager.yaml의 readinessProbe timeoutSeconds보다 짧아야, kubelet이 끊기 전에 원인을 로그에 남긴다.
const readyTimeout = 2 * time.Second

// ContainerdReadyCheck는 version(containerd에 실제로 보내는 요청)이 성공해야 통과하는 readiness 검사다.
// 접속하지 못하면 체크포인트가 전부 실패하는데도 Pod가 Ready로 보이는 일을 막는다.
// kubelet의 probe 실패 이벤트에는 응답 본문이 담기지 않으므로 원인 오류는 로그에 남긴다.
func ContainerdReadyCheck(version func(context.Context) error) func(*http.Request) error {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), readyTimeout)
		defer cancel()
		if err := version(ctx); err != nil {
			err = fmt.Errorf("cannot reach containerd at %s: %w", containerdSocket, err)
			logf.Log.WithName("readyz").Error(err, "Not ready")
			return err
		}
		return nil
	}
}
