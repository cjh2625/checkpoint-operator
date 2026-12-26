#!/usr/bin/env bash
# 웹훅 서버 인증서를 검증할 CA를 ValidatingWebhookConfiguration의 caBundle에 채우고, 채운 결과를 검증한다.
#
# 왜 필요한가: caBundle은 환경마다(인증서를 다시 만들 때마다) 다른 값이다. 그래서 config/webhook/manifests.yaml에는 값 대신 자리표시자가 있고,
# 그 매니페스트는 `kubectl apply -f`로 단독 적용할 수 없다(자리표시자는 base64가 아니라 서버가 거부하므로 아무것도 바뀌지 않는다).
# 이 스크립트가 클러스터의 실제 인증서 Secret에서 값을 읽어 자리표시자를 치환해 한 번에 적용하거나(--apply), 이미 깔린 설정의 caBundle만 바꾼다.
#
# 인증서 발급, Secret 생성, 적용, 검증 순서는 README.md의 "Pod Admission Webhook 설치" 참고. 인증서 자동 갱신은 없다(재발급하면 Secret을 바꾸고
# 이 스크립트를 다시 실행한다). 운영용으로는 cert-manager가 권장이다.
#
# caBundle에는 서버 인증서가 아니라 그것을 검증할 수 있는 CA 인증서가 들어가야 한다. 지금은 자체 서명 인증서 하나를 서버 인증서이자 CA로 쓰므로
# 둘이 같아서 동작한다. Secret에 ca.crt가 있으면 그것을(별도 CA가 서명한 서버 인증서), 없으면 tls.crt를 쓰되 자체 서명일 때만 허용한다.
#
# 사용법: hack/webhook-cabundle.sh [옵션]
#   -n, --namespace NS     인증서 Secret과 웹훅 Service의 네임스페이스 (기본 pco-system)
#       --secret NAME      인증서 Secret (기본 pco-webhook-server-cert)
#       --service NAME     웹훅 Service. 이 Service를 가리키는 항목만 채운다 (기본 pco-webhook-service)
#       --vwc NAME         ValidatingWebhookConfiguration (기본 validating-webhook-configuration)
#       --apply FILE       FILE(config/webhook/manifests.yaml)의 caBundle 자리표시자를 실제 CA로 바꿔 한 번에 apply한 뒤 검증한다.
#                          자리표시자가 아닌 caBundle 값이 박혀 있거나 자리표시자가 없으면 거부한다. 처음 설치와 기존 설치 재배포 모두 이 방법을 쓴다.
#                          apply 전에 kubectl diff로 caBundle 외에 바뀌는 줄을 보여 준다.
#       --dry-run          무엇을 바꿀지만 출력하고 바꾸지 않는다(--apply와 함께 쓰면 서버 dry-run)
#       --verify-only      바꾸지 않고 검증만 한다(불일치면 실패)
#       --no-probe         2단계 검증(실제 웹훅 호출)을 건너뛴다. 기본은 임시 네임스페이스를 만들어 호출해 본다
# 종료 코드: 0 정상 / 1 검증 실패·불일치 / 2 사용법·사전 조건 오류
# 필요: kubectl(클러스터 관리자), openssl, base64, sed, grep, diff
set -euo pipefail

NS=pco-system SECRET=pco-webhook-server-cert SVC=pco-webhook-service VWC=validating-webhook-configuration
DRY=0 VERIFY_ONLY=0 PROBE=1 APPLY_FILE=""
# manifests.yaml의 caBundle 자리표시자. base64가 아닌 문자('-', '_', '.')가 들어 있어 apiserver가 거부하므로, 실수로 단독 apply해도 아무것도 바뀌지 않는다.
PLACEHOLDER='CABUNDLE-PLACEHOLDER_run_hack-webhook-cabundle.sh_--apply'
KUBECTL=${KUBECTL:-kubectl}

die() { echo "ERROR: $*" >&2; exit "${2:-1}"; }
usage() { sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 2; }
while [ $# -gt 0 ]; do
	case $1 in
	-n | --namespace) NS=$2; shift 2 ;;
	--secret) SECRET=$2; shift 2 ;;
	--service) SVC=$2; shift 2 ;;
	--vwc) VWC=$2; shift 2 ;;
	--apply) APPLY_FILE=$2; shift 2 ;;
	--dry-run) DRY=1; shift ;;
	--verify-only) VERIFY_ONLY=1; shift ;;
	--no-probe) PROBE=0; shift ;;
	-h | --help) usage ;;
	*) echo "unknown option: $1" >&2; usage ;;
	esac
done
for c in "$KUBECTL" openssl base64 sed grep diff; do command -v "$c" > /dev/null || die "$c not found" 2; done
[ -z "$APPLY_FILE" ] || [ $VERIFY_ONLY -eq 0 ] || die "--apply and --verify-only cannot be combined" 2

T=$(mktemp -d); PROBE_NS=""
cleanup() { [ -n "$PROBE_NS" ] && "$KUBECTL" delete namespace "$PROBE_NS" --wait=false > /dev/null 2>&1 || true; rm -rf "$T"; }
trap cleanup EXIT
k() { "$KUBECTL" "$@"; }
b64() { base64 | tr -d '\n'; }

# ---------- 1. 인증서 Secret에서 CA를 고른다 ----------
secret_field() { k get secret "$SECRET" -n "$NS" -o "jsonpath={.data.$1}" 2> /dev/null || true; }
k get secret "$SECRET" -n "$NS" > /dev/null 2>&1 || die "Secret $NS/$SECRET not found (create the TLS Secret first)" 2
TLS_CRT=$(secret_field 'tls\.crt'); TLS_KEY=$(secret_field 'tls\.key'); CA_CRT=$(secret_field 'ca\.crt')
[ -n "$TLS_CRT" ] && [ -n "$TLS_KEY" ] || die "Secret $NS/$SECRET has no tls.crt/tls.key" 2
echo "$TLS_CRT" | base64 -d > "$T/tls.crt"; echo "$TLS_KEY" | base64 -d > "$T/tls.key"
# 체인이 들어 있어도 첫 인증서(서버 인증서)만 검증 대상이다.
openssl x509 -in "$T/tls.crt" -out "$T/leaf.pem" 2> /dev/null || die "tls.crt is not a valid certificate" 1

if [ -n "$CA_CRT" ]; then
	echo "$CA_CRT" | base64 -d > "$T/ca.pem"; CA_SOURCE="ca.crt (separate CA)"
else
	subj=$(openssl x509 -in "$T/leaf.pem" -noout -subject | sed 's/^subject= *//'); iss=$(openssl x509 -in "$T/leaf.pem" -noout -issuer | sed 's/^issuer= *//')
	[ "$subj" = "$iss" ] || die "Secret has no ca.crt and tls.crt is not self-signed (issuer: $iss). caBundle needs the CA that signed the server certificate: add it to the Secret as ca.crt." 1
	cp "$T/leaf.pem" "$T/ca.pem"; CA_SOURCE="tls.crt (self-signed: the server certificate doubles as the CA)"
fi
openssl x509 -in "$T/ca.pem" -noout > /dev/null 2>&1 || die "the chosen CA is not a valid PEM certificate" 1
echo "CA source : $CA_SOURCE"
echo "CA subject: $(openssl x509 -in "$T/ca.pem" -noout -subject | sed 's/^subject= *//')"
echo "CA sha256 : $(openssl x509 -in "$T/ca.pem" -noout -fingerprint -sha256 | sed 's/.*=//')"

# 이 CA로 서버 인증서가 서비스 DNS 이름에 대해 검증되고 키와 짝인지 확인한다(apiserver가 하는 검증과 같은 조건).
HOST="$SVC.$NS.svc"
openssl verify -CAfile "$T/ca.pem" -verify_hostname "$HOST" "$T/leaf.pem" > "$T/verify.txt" 2>&1 || { cat "$T/verify.txt" >&2; die "the server certificate does not verify against the chosen CA for host $HOST" 1; }
[ "$(openssl x509 -in "$T/leaf.pem" -noout -pubkey | sed 's/ //g')" = "$(openssl pkey -in "$T/tls.key" -pubout 2> /dev/null | sed 's/ //g')" ] || die "tls.key does not match tls.crt" 1
openssl x509 -in "$T/leaf.pem" -noout -checkend 0 > /dev/null || die "the server certificate has expired ($(openssl x509 -in "$T/leaf.pem" -noout -enddate))" 1
openssl x509 -in "$T/leaf.pem" -noout -checkend $((30 * 86400)) > /dev/null || echo "WARNING: the server certificate expires within 30 days ($(openssl x509 -in "$T/leaf.pem" -noout -enddate))" >&2
echo "server cert: verifies for $HOST against the CA; key matches; $(openssl x509 -in "$T/leaf.pem" -noout -enddate)"
CA_B64=$(b64 < "$T/ca.pem")

# ---------- 1b. --apply: 자리표시자를 실제 CA로 바꿔 한 번에 적용 ----------
if [ -n "$APPLY_FILE" ]; then
	[ -f "$APPLY_FILE" ] || die "manifest $APPLY_FILE not found" 2
	# 환경 고유 값이 매니페스트에 다시 박히는 것을 막는다: caBundle 줄은 모두 자리표시자여야 한다.
	LITERAL=$(grep -E '^[[:space:]]*caBundle:' "$APPLY_FILE" | grep -vF "$PLACEHOLDER" || true)
	[ -z "$LITERAL" ] || die "$APPLY_FILE has a caBundle that is not the placeholder (a literal certificate must not be committed): $(echo "$LITERAL" | head -1 | cut -c1-80)" 2
	[ "$(grep -cF "$PLACEHOLDER" "$APPLY_FILE")" -gt 0 ] || die "no caBundle placeholder ($PLACEHOLDER) found in $APPLY_FILE" 2
	sed "s|$PLACEHOLDER|$CA_B64|g" "$APPLY_FILE" > "$T/applied.yaml"
	! grep -qF "$PLACEHOLDER" "$T/applied.yaml" || die "a placeholder is still left after substitution" 1
	# 바뀌는 내용 미리 보기(caBundle·관리 값 제외). 새 설치면 모두 새로 만들어지므로 비어 있을 수 있다.
	k diff -f "$T/applied.yaml" > "$T/apply-diff.txt" 2> "$T/apply-diff.err" || true
	grep -E '^[+-][^+-]' "$T/apply-diff.txt" | grep -vE '^[+-][[:space:]]*(caBundle|resourceVersion|generation|kubectl\.kubernetes\.io/last-applied-configuration):' > "$T/apply-diff-other.txt" || true
	echo "apply     : $APPLY_FILE, placeholder -> CA ($(grep -cF "$PLACEHOLDER" "$APPLY_FILE") place(s)); lines changing besides caBundle: $(wc -l < "$T/apply-diff-other.txt")"
	[ ! -s "$T/apply-diff-other.txt" ] || { head -20 "$T/apply-diff-other.txt" | sed 's/^/            /'; }
	if [ $DRY -eq 1 ]; then k apply --dry-run=server -f "$T/applied.yaml" | sed 's/^/dry-run   : /'; exit 0; fi
	k apply -f "$T/applied.yaml" | sed 's/^/apply     : /'
fi

# ---------- 2. 채울 항목 찾기 ----------
k get validatingwebhookconfiguration "$VWC" > /dev/null 2>&1 || die "ValidatingWebhookConfiguration $VWC not found (run with --apply config/webhook/manifests.yaml for a first install)" 2
mapfile -t ROWS < <(k get validatingwebhookconfiguration "$VWC" -o jsonpath='{range .webhooks[*]}{.name}{"|"}{.clientConfig.service.namespace}{"/"}{.clientConfig.service.name}{"|"}{.clientConfig.caBundle}{"\n"}{end}')
IDX=() NAMES=() CURRENT=()
for i in "${!ROWS[@]}"; do
	IFS='|' read -r name ref cur <<< "${ROWS[$i]}"
	if [ "$ref" = "$NS/$SVC" ]; then IDX+=("$i"); NAMES+=("$name"); CURRENT+=("$cur"); fi
done
[ ${#IDX[@]} -gt 0 ] || die "no webhook entry in $VWC points at service $NS/$SVC" 2
echo "entries   : ${NAMES[*]}"

# 전후 비교용: caBundle과 서버가 매번 바꾸는 값(resourceVersion, generation)을 뺀 나머지 전체.
snapshot() { k get validatingwebhookconfiguration "$VWC" -o yaml | grep -vE '^[[:space:]]+(caBundle|resourceVersion|generation):'; }
snapshot > "$T/before.yaml"

# ---------- 3. 채우기(caBundle만 JSON patch) ----------
OPS="" CHANGES=()
for j in "${!IDX[@]}"; do
	if [ "${CURRENT[$j]}" != "$CA_B64" ]; then
		OPS="${OPS:+$OPS,}{\"op\":\"replace\",\"path\":\"/webhooks/${IDX[$j]}/clientConfig/caBundle\",\"value\":\"$CA_B64\"}"; CHANGES+=("${NAMES[$j]}")
	fi
done
if [ -n "$APPLY_FILE" ]; then
	[ ${#CHANGES[@]} -eq 0 ] || die "after --apply these entries still do not carry the CA: ${CHANGES[*]}" 1
	echo "caBundle  : set by --apply in all ${#NAMES[@]} entries"
elif [ $VERIFY_ONLY -eq 1 ]; then
	[ ${#CHANGES[@]} -eq 0 ] || die "caBundle differs from the Secret's CA in: ${CHANGES[*]} (run without --verify-only to fix)" 1
	echo "verify-only: all ${#NAMES[@]} entries already match"
elif [ ${#CHANGES[@]} -eq 0 ]; then
	echo "caBundle  : already up to date, nothing changed"
elif [ $DRY -eq 1 ]; then
	echo "dry-run   : would replace caBundle of: ${CHANGES[*]}"; exit 0
else
	k patch validatingwebhookconfiguration "$VWC" --type=json -p "[$OPS]" > /dev/null
	echo "caBundle  : replaced in: ${CHANGES[*]}"
fi

# ---------- 4. 검증 (1): 바뀐 것은 caBundle뿐이고, 값이 Secret의 CA와 일치한다 ----------
snapshot > "$T/after.yaml"
diff -u "$T/before.yaml" "$T/after.yaml" > "$T/diff.txt" || { cat "$T/diff.txt" >&2; die "something other than caBundle changed in $VWC" 1; }
if [ -n "$APPLY_FILE" ]; then
	# 이 비교의 '전'은 --apply를 끝낸 상태다. 적용으로 rules·selector 등이 바뀌었을 수 있으므로 적용 전과 같다고 말하지 않는다.
	echo "check 1a  : apart from caBundle, $VWC matches its state right after --apply (not compared with the state before --apply)"
else
	echo "check 1a  : nothing in $VWC changed except caBundle (rules, namespaceSelector, failurePolicy, timeout, ... identical before/after)"
fi
mapfile -t NOW < <(k get validatingwebhookconfiguration "$VWC" -o jsonpath='{range .webhooks[*]}{.name}{"|"}{.clientConfig.service.namespace}{"/"}{.clientConfig.service.name}{"|"}{.clientConfig.caBundle}{"\n"}{end}')
BAD=0
for row in "${NOW[@]}"; do
	IFS='|' read -r name ref cur <<< "$row"
	[ "$ref" = "$NS/$SVC" ] || continue
	if [ "$cur" = "$CA_B64" ]; then echo "check 1b  : OK  $name matches the Secret's CA"; else echo "check 1b  : MISMATCH $name" >&2; BAD=1; fi
done
[ $BAD -eq 0 ] || die "caBundle does not match the Secret's CA" 1

# ---------- 5. 검증 (2): 실제 웹훅 호출이 TLS 오류 없이 되는가 ----------
if [ $PROBE -eq 0 ]; then echo "check 2   : skipped (--no-probe)"; exit 0; fi
# set -e/pipefail 아래서 일치하는 줄이 없어도(grep 종료 코드 1) 죽지 않게 한다.
metric() { k get --raw /metrics 2> /dev/null | grep -E "^apiserver_admission_webhook_$1\{" || true; }
metric_sum() { # $1 metric  $2 webhook name  $3 (선택) 줄에 더 있어야 하는 문자열, 예: code="200"
	local lines; lines=$(metric "$1" | grep "name=\"$2\"" || true)
	[ -z "${3:-}" ] || lines=$(printf '%s\n' "$lines" | grep "$3" || true)
	printf '%s\n' "$lines" | awk 'NF {s+=$NF} END{print s+0}'
}
if [ -z "$(metric request_total)" ]; then echo "WARNING: apiserver metrics are not readable with this identity; check 2 will only use the visible Warning/403" >&2; HAVE_METRICS=0; else HAVE_METRICS=1; fi
# 실패 판정: 호출이 5xx(TLS·연결 실패는 apiserver가 503으로 센다)이거나 fail-open이 늘었다. 4xx(예: 보안 웹훅의 의도된 403 거부)는 실패가 아니다.
declare -A OK200 FAILOPEN ERR5
for n in "${NAMES[@]}"; do OK200[$n]=$(metric_sum request_total "$n" 'code="200"'); ERR5[$n]=$(metric_sum request_total "$n" 'code="5'); FAILOPEN[$n]=$(metric_sum fail_open_count "$n"); done

PROBE_NS="pco-cabundle-probe-$$"
k create namespace "$PROBE_NS" > /dev/null
POD_YAML='apiVersion: v1
kind: Pod
metadata: {name: probe, labels: {app: cabundle-probe}}
spec:
  restartPolicy: Always
  containers: [{name: c, image: "registry.k8s.io/pause:3.9"}]'
# (a) Pod 생성(서버 dry-run): 보안 웹훅(pod-restore-guard)과 Pod 경고 웹훅이 호출된다.
echo "$POD_YAML" | k apply -n "$PROBE_NS" --dry-run=server -f - > "$T/p-pod.txt" 2>&1 || { cat "$T/p-pod.txt" >&2; die "server dry-run Pod create failed (a webhook call error?)" 1; }
# (b) 실제 Pod(Always)를 하나 만들어 두고, 그것을 고르는 Checkpoint를 서버 dry-run으로 만든다: Checkpoint 경고 웹훅이 경고를 돌려줘야 한다.
echo "$POD_YAML" | k apply -n "$PROBE_NS" -f - > /dev/null 2>&1 || die "could not create the probe Pod" 1
sleep 1
printf 'apiVersion: checkpoint.example.com/v1alpha1\nkind: Checkpoint\nmetadata: {name: probe}\nspec:\n  targetPodSelector: {matchLabels: {app: cabundle-probe}}\n  baseCheckpointInterval: 60s\n' |
	k apply -n "$PROBE_NS" --dry-run=server -f - > "$T/p-cp.txt" 2>&1 || { cat "$T/p-cp.txt" >&2; die "server dry-run Checkpoint create failed" 1; }
# (c) 기존 보안 웹훅이 의도대로 막는가: 일반 사용자가 restore-refs 애너테이션을 단 Pod를 만들면 pod-restore-guard가 403으로 거부해야 한다.
printf 'apiVersion: v1\nkind: Pod\nmetadata:\n  name: probe-guard\n  annotations: {checkpoint.example.com/restore-refs: "{\\"c\\":\\"checkpoint.local/auto/x:1\\"}"}\nspec:\n  restartPolicy: Never\n  containers: [{name: c, image: "registry.k8s.io/pause:3.9"}]\n' |
	k apply -n "$PROBE_NS" --dry-run=server -f - > "$T/p-guard.txt" 2>&1 && GUARD_OK=0 || GUARD_OK=1
if [ $GUARD_OK -eq 1 ] && grep -q 'pod-restore-guard' "$T/p-guard.txt" && grep -q 'denied the request' "$T/p-guard.txt"; then
	echo "check 2c  : OK  pod-restore-guard still rejects a restore-refs Pod from a non-operator identity (403)"
else cat "$T/p-guard.txt" >&2; die "pod-restore-guard did not reject the restore-refs probe Pod as expected" 1; fi
if grep -q '^Warning: Target Pod' "$T/p-cp.txt"; then echo "check 2b  : OK  the Checkpoint webhook answered over TLS and returned its warning: $(grep -m1 '^Warning' "$T/p-cp.txt" | cut -c1-110)..."
else cat "$T/p-cp.txt" >&2; die "the Checkpoint webhook returned no warning for an Always Pod (TLS error? the webhook is fail-open, so a broken one looks silent)" 1; fi
# (d) 메트릭: 호출된 항목이 모두 200이고 fail-open(연결·TLS 실패를 무시한 횟수)이 늘지 않았다.
if [ $HAVE_METRICS -eq 1 ]; then
	FAIL=0
	for n in "${NAMES[@]}"; do
		d200=$(( $(metric_sum request_total "$n" 'code="200"') - OK200[$n] )); dfo=$(( $(metric_sum fail_open_count "$n") - FAILOPEN[$n] ))
		derr=$(( $(metric_sum request_total "$n" 'code="5') - ERR5[$n] ))
		if [ "$dfo" -gt 0 ] || [ "$derr" -gt 0 ]; then echo "check 2d  : FAIL $n: +$d200 ok, +$derr 5xx, +$dfo fail-open (TLS/connection error)" >&2; FAIL=1
		elif [ "$d200" -gt 0 ]; then echo "check 2d  : OK  $n: +$d200 calls answered 200, no failures"
		else echo "check 2d  : --  $n: not called by the probes (its rules did not match them)"; fi
	done
	[ $FAIL -eq 0 ] || die "a webhook call failed during the probe" 1
fi
echo "done"
