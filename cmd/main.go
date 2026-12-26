/*
Copyright 2026 cjh2625.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"

	// 모든 쿠버네티스 클라이언트 인증 플러그인(Azure, GCP, OIDC 등)을 불러와 exec-entrypoint와 run이 쓸 수 있게 한다.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
	"github.com/cjh2625/checkpoint-operator/internal/checkpoint"
	"github.com/cjh2625/checkpoint-operator/internal/controller"
	podwebhook "github.com/cjh2625/checkpoint-operator/internal/webhook"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(checkpointv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var maxConcurrentReconciles int
	var volumeBackupMode string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	// --leader-elect 플래그를 일부러 두지 않는다. 이 컨트롤러는 노드마다 하나씩 도는 DaemonSet이고 각 인스턴스는 자기 노드의 containerd 소켓만 쓴다(config/manager/manager.yaml).
	// 리더 선출은 하나만 일하고 나머지는 대기하는 구조를 가정하므로 리더가 아닌 노드의 Pod를 아무도 처리하지 못한다.
	// 대신 ownsTarget(internal/controller)이 각 인스턴스가 자기 노드의 CR만 처리하게 해서, 모두 선출 없이 돌아도 안전하다.
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	// 인스턴스마다 자기 노드의 CR만 처리한다. 4면 긴 체크포인트 pause가 세 개 진행 중이어도 장애 감지용 워커가 하나 남는다.
	// 더 늘려도 병렬 tar 백업이 한 노드의 디스크를 같이 쓰므로 도움이 안 된다.
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 4,
		"How many Checkpoint resources to reconcile concurrently.")
	flag.StringVar(&volumeBackupMode, "volume-backup-mode", checkpoint.BackupSnapshotKeep,
		"Default for CRs without spec.volumeBackupMode - how ephemeral volumes are backed up: "+
			checkpoint.BackupTar+" (archive while paused), "+
			checkpoint.BackupSnapshotArchive+" (snapshot while paused, archive after resume) or "+
			checkpoint.BackupSnapshotKeep+" (snapshot while paused, kept as the backup).")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// enable-http2가 false(기본)면 HTTP/2를 끈다. HTTP/2 Stream Cancellation과 Rapid Reset 취약점(CVE)을 피하기 위해서다.
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// 웹훅 TLS 옵션 초기값.
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// 메트릭 엔드포인트는 config/default/kustomization.yaml에서 켜고, 아래 옵션으로 서버를 설정한다(https://book.kubebuilder.io/reference/metrics.html).
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider가 메트릭 엔드포인트를 인증·인가로 보호해 허가된 사용자와 서비스어카운트만 접근하게 한다. RBAC은 config/rbac/kustomization.yaml에서 설정한다.
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// 인증서를 지정하지 않으면 controller-runtime이 메트릭 서버용 자체 서명 인증서를 만든다. 개발·시험에는 편하지만 운영에는 권장하지 않는다.
	// cert-manager를 쓰려면 config/default와 config/prometheus의 해당 항목 주석을 풀어야 한다.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		// LeaderElection 없음 - 위 --leader-elect 설명 참고.
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	containerdCheckpointer, err := checkpoint.NewContainerdCheckpointer(context.Background())
	if err != nil {
		setupLog.Error(err, "Failed to connect to containerd; is /run/containerd/containerd.sock mounted?")
		os.Exit(1)
	}
	defer containerdCheckpointer.Close()
	if !checkpoint.ValidBackupMode(volumeBackupMode) {
		setupLog.Error(nil, "Invalid --volume-backup-mode", "value", volumeBackupMode)
		os.Exit(1)
	}
	containerdCheckpointer.BackupMode = volumeBackupMode
	// 볼륨 백업·스냅샷·pause 마커 디렉터리를 소유자만 읽게(0700) 한다. kubelet이 hostPath를 0755로 만들어서 코드의 MkdirAll(0700)이 적용되지 않는다. 실패해도 시작은 막지 않는다.
	if changed, err := checkpoint.EnsurePrivateDirs(); err != nil {
		setupLog.Error(err, "Failed to restrict work directories to owner-only (0700); they stay readable by other users on the node")
	} else if len(changed) > 0 {
		setupLog.Info("Restricted work directories to owner-only (0700)", "directories", changed)
	}
	// 조정 시작 전에: 이전 인스턴스가 Pod 재개와 압축 확정 사이에 멈췄을 수 있다.
	if n, err := containerdCheckpointer.CleanupStaleBackups(context.Background()); err != nil {
		setupLog.Error(err, "Failed to clean up uncommitted volume snapshots")
	} else if n > 0 {
		setupLog.Info("Cleaned up uncommitted volume snapshots", "count", n)
	}
	// 그다음 어떤 CR도 참조하지 않는 것(예: 저장은 됐지만 status에 기록되지 못한 체크포인트)을 지운다. CR 목록을 읽을 수 없으면 건너뛴다.
	if ledger, err := controller.CheckpointLedger(context.Background(), mgr.GetAPIReader()); err != nil {
		setupLog.Error(err, "Skipping cleanup of unreferenced checkpoints: cannot list Checkpoint resources")
	} else if imgs, bks, err := containerdCheckpointer.CleanupUnreferenced(context.Background(), ledger); err != nil {
		setupLog.Error(err, "Failed to clean up unreferenced checkpoints", "deletedImages", imgs, "deletedBackups", bks)
	} else {
		setupLog.Info("Cleaned up unreferenced checkpoints", "images", len(imgs), "backups", len(bks),
			"ledgerRefs", len(ledger), "deletedImages", imgs, "deletedBackups", bks)
	}

	if err := (&controller.CheckpointReconciler{
		Client:       mgr.GetClient(),
		Scheme:       mgr.GetScheme(),
		Checkpointer: containerdCheckpointer,
		Recorder:     mgr.GetEventRecorder("checkpoint-controller"),
		APIReader:    mgr.GetAPIReader(),

		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "checkpoint")
		os.Exit(1)
	}
	// 매니저가 도는 동안, 이 프로세스의 이전 인스턴스가 체크포인트 도중 죽거나 재시작해 멈춘 채 남긴 컨테이너를 재개한다(internal/checkpoint/pause_marker.go).
	if err := mgr.Add(&checkpoint.PauseMarkerRecoverer{Checkpointer: containerdCheckpointer}); err != nil {
		setupLog.Error(err, "Failed to register pause marker recoverer")
		os.Exit(1)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &corev1.Pod{}).
		WithValidator(&podwebhook.PodRestoreGuard{Client: mgr.GetClient()}).
		Complete(); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "Pod")
		os.Exit(1)
	}
	// Checkpoint 생성·수정 때 restartPolicy가 Never가 아닌 대상 Pod를 kubectl 경고로 알린다(거부 없음). 경로는 기본값(/validate-checkpoint-example-com-v1alpha1-checkpoint).
	if err := ctrl.NewWebhookManagedBy(mgr, &checkpointv1alpha1.Checkpoint{}).
		WithValidator(&podwebhook.CheckpointRestartPolicyWarner{Client: mgr.GetClient()}).
		Complete(); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "Checkpoint")
		os.Exit(1)
	}
	// Pod 생성 때(Checkpoint가 먼저 있는 순서) 같은 경고를 보인다. PodRestoreGuard와 경로가 겹치지 않게 사용자 지정 경로를 쓴다(거부 없음, Checkpoint 목록은 캐시에서).
	if err := ctrl.NewWebhookManagedBy(mgr, &corev1.Pod{}).
		WithValidator(&podwebhook.PodRestartPolicyWarner{Client: mgr.GetClient()}).
		WithValidatorCustomPath("/validate-v1-pod-restart-policy").
		Complete(); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "Pod restartPolicy warning")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	// readiness만 containerd를 확인한다. liveness에 넣으면 권한 문제처럼 재시작으로 안 풀리는 상태에서 재시작만 반복한다.
	containerdReady := checkpoint.ContainerdReadyCheck(func(ctx context.Context) error {
		_, err := containerdCheckpointer.Client.Version(ctx)
		return err
	})
	if err := mgr.AddReadyzCheck("readyz", containerdReady); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
