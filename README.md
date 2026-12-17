# log-api

`team5` 네임스페이스 앱들(frontend, backend, log-api)의 **로그(LokiStack)**와 **지표(Thanos Querier)**를 조회해서,
프론트 관리자 페이지(`/admin/logs`, `/admin/metrics`)가 쓰는 형태로 정제해 돌려주는 얇은 API 서버입니다.

- 브라우저는 LogQL/PromQL을 보내지 않습니다. 구간·서비스·레벨·검색어 같은 정해진 값만 받고, 쿼리는 서버가 만듭니다.
- 조회 범위는 `TARGET_NAMESPACE` 하나로 고정입니다. 모든 LogQL 셀렉터와 PromQL 매처에 네임스페이스가 들어갑니다.
- 업스트림 호출에는 ServiceAccount 토큰을 쓰고, 토큰은 응답이나 로그에 남기지 않습니다.

## 구조

```
cmd/server/main.go     설정 로드, 클라이언트 생성, 라우팅, graceful shutdown
internal/config        환경변수 검증 (Load(lookupEnv))
internal/upstream      공통 HTTP 클라이언트 (Bearer 토큰, 서비스 CA, 타임아웃, 10초 캐시, 32MiB 제한, 병렬 실행)
internal/loki          LokiStack 질의 + LogQL 빌더 (schema.go에 데이터 모델별 라벨 이름)
internal/prom          Thanos 질의 + PromQL 빌더, 이벤트 탐지 규칙
internal/normalize     원본 한 줄 → 로그 항목 (JSON / nginx combined / 텍스트)
internal/api           핸들러, 파라미터 검증, 응답 DTO, 오류 매핑
internal/auth          관리자 확인 미들웨어 (none / jwt)
internal/observe       자체 요청 로그, /metrics
deploy/                OpenShift 매니페스트 (kustomize)
```

## API

| 경로 | 설명 |
|---|---|
| `GET /api/logs/v1/services` | 설정된 서비스 표시 이름 (SERVICES 순서) |
| `GET /api/logs/v1/entries?from&to&services&levels&q&request_id&limit&cursor` | 최신순 로그, `nextCursor`, `total` |
| `GET /api/logs/v1/stats?from&to&services&levels&q&request_id&step` | 레벨별 버킷, 합계, 많이 난 에러 5개 |
| `GET /api/metrics/v1/query?from&to&services&step` | 요청 수·에러율·p95·CPU·메모리 시계열, 요약, 직전 구간 요약 |
| `GET /api/metrics/v1/events?from&to&services` | 에러율 급증·응답 지연·파드 재시작 (최신순, 최대 50개) |
| `GET /api/metrics/v1/pods?services` | 현재 파드 상태 |
| `GET /healthz`, `GET /readyz`, `GET /metrics` | 인증 제외. `/metrics`는 Route로 노출하지 않음 |

응답 형태는 프론트(`src/api/logs.js`, `src/api/metrics.js`)가 쓰는 계약 그대로입니다. 시각은 모두 밀리초 epoch이고, 오류는 `{"error": "한국어 메시지"}`
(400 / 401 / 403 / 502 / 504) 형태입니다. 업스트림의 상세 오류는 서버 로그에만 남깁니다.

## 환경변수

| 변수 | 기본값 | 설명 |
|---|---|---|
| `PORT` | `8080` | 리슨 포트 (로컬은 8081) |
| `TARGET_NAMESPACE` | `team5` | 조회 대상 네임스페이스 |
| `SERVICES` | (필수) | `표시이름=파드정규식` 쉼표 구분. 예: `data-api=^backend-,frontend=^frontend-,log-api=^log-api-` |
| `LOKI_URL` | (필수) | 예: `https://logging-loki-gateway-http.openshift-logging.svc:8080/api/logs/v1/application` |
| `LOKI_SCHEMA` | `viaq` | OpenShift Logging 데이터 모델. `viaq` 또는 `otel` |
| `PROM_URL` | `https://thanos-querier.openshift-monitoring.svc:9092` | 테넌시 포트. 모든 질의에 `namespace=`가 붙습니다 |
| `TOKEN_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | 1분마다 다시 읽습니다 (토큰 로테이션 대비) |
| `TOKEN` | 없음 | 로컬 개발용 (`oc whoami -t`). 있으면 TOKEN_FILE보다 우선 |
| `CA_FILE` | `/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt` | 시스템 CA와 합쳐서 사용. 직접 지정했는데 읽을 수 없으면 시작 실패 |
| `INSECURE_SKIP_VERIFY` | `false` | 로컬 port-forward 전용. 켜면 시작할 때 Warn 로그 |
| `UPSTREAM_TIMEOUT` | `15s` | 업스트림 요청 하나의 타임아웃. API 요청 하나의 전체 예산은 이 값의 2배 |
| `AUTH_MODE` | (필수) | `none` 또는 `jwt`. 기본값이 없어서 실수로 열리지 않습니다 |
| `JWT_SECRET` | 없음 | `AUTH_MODE=jwt`일 때 필수 (32바이트 이상, HS256). 데이터 백엔드와 같은 값 |

설정이 잘못되면 시작하자마자 종료합니다(fail fast). 서비스 정규식은 시작할 때 컴파일해서 검증합니다.

## 로컬 실행

```bash
# 1) 게이트웨이와 Thanos에 port-forward (이름은 클러스터에 맞게)
oc -n openshift-logging port-forward svc/logging-loki-gateway-http 3100:8080 &
oc -n openshift-monitoring port-forward svc/thanos-querier 9092:9092 &

# 2) 실행
TOKEN=$(oc whoami -t) \
INSECURE_SKIP_VERIFY=true AUTH_MODE=none PORT=8081 \
SERVICES='data-api=^backend-,frontend=^frontend-,log-api=^log-api-' \
LOKI_URL=https://localhost:3100/api/logs/v1/application \
PROM_URL=https://localhost:9092 \
go run ./cmd/server

# 3) 확인
now=$(($(date +%s)*1000)); curl "localhost:8081/api/logs/v1/entries?from=$((now-3600000))&to=$now&limit=5"
```

프론트에서는 vite 프록시가 `/api/logs`, `/api/metrics`를 `localhost:8081`로 보내도록 바꾸고
`VITE_USE_MOCK_LOGS=false VITE_USE_MOCK_METRICS=false`로 실행합니다 (프론트 레포에서 작업).

## 테스트

```bash
go vet ./...
go test ./...
```

- `internal/normalize`: slog JSON, nginx 정상/404/502, 여러 줄 스택트레이스, 빈 줄, 깨진 JSON, 아주 긴 줄
- `internal/loki`, `internal/prom`: 빌더 결과 문자열 (따옴표·역슬래시·정규식 특수문자 이스케이프, 네임스페이스 고정),
  같은 나노초에 여러 줄이 있을 때 페이지네이션에서 중복이나 누락이 없는지, 이벤트 탐지 규칙
- `internal/api`: 가짜 Loki/Prometheus(`httptest`)로 실제 응답 형태, 400 / 401 / 403 / 502 / 504

## 배포 (OpenShift / ROSA, Argo CD)

클러스터 배포는 [PNU-IoT-Term/deployManifest](https://github.com/PNU-IoT-Term/deployManifest)를 Argo CD가 동기화하는 방식입니다
(`apps/<이름>/` → Argo CD Application, `prune` + `selfHeal`). 콘솔에서 직접 고친 내용은 Git 내용으로 되돌아가므로,
log-api도 같은 흐름으로 올립니다.

1. **이미지 빌드**: backend처럼 클러스터 내부 레지스트리에 `image-registry.openshift-image-registry.svc:5000/team5/log-api:<git-sha>`로 빌드합니다
   (이 레포의 `Dockerfile` 사용).
2. **매니페스트**: 이 레포의 `deploy/` 폴더를 deployManifest의 `apps/log-api/`로 복사하고, `deployment.yaml`의 이미지 태그를 채웁니다.
3. **Argo CD Application** 등록 (deployManifest `argocd/`에 추가):
   ```yaml
   apiVersion: argoproj.io/v1alpha1
   kind: Application
   metadata:
     name: log-api
     finalizers:
       - resources-finalizer.argocd.argoproj.io
   spec:
     project: team5
     source:
       repoURL: https://github.com/PNU-IoT-Term/deployManifest.git
       targetRevision: main
       path: apps/log-api
     destination:
       server: https://kubernetes.default.svc
       namespace: team5
     syncPolicy:
       automated:
         prune: true
         selfHeal: true
   ```

아직 확인되지 않아 `CHANGE-ME`로 남겨 둔 값:

| 값 | 확인 방법 | 바꿀 곳 |
|---|---|---|
| 이미지 태그 | 빌드한 커밋 해시 | `deploy/deployment.yaml`의 `image` |
| 사용자 워크로드 모니터링 | `oc get pods -n openshift-user-workload-monitoring` | 꺼져 있으면 `kustomization.yaml`에서 `servicemonitor.yaml` 제외 |

`LOKI_URL`은 OpenShift Logging 기본값(`logging-loki-gateway-http.openshift-logging.svc`)으로 넣었습니다.
team5 권한으로는 LokiStack 이름을 조회할 수 없어 배포 후 확인이 필요합니다. log-api 로그에 연결 실패가 찍히면 이 이름이 틀린 것입니다.

확인된 값: 콘솔 로그 화면이 ViaQ 라벨(`kubernetes_namespace_name`)을 써서 `LOKI_SCHEMA=viaq`, 네임스페이스 `team5`, Deployment `backend`(→ `data-api`), `frontend`,
Route 호스트 `frontend-team5.apps.rosa.inst3-rosa.8kej.p3.openshiftapps.com`
(backend-api Route가 `/api`, log-api Route가 더 구체적인 `/api/logs`, `/api/metrics`를 가져갑니다).

Argo CD 없이 직접 확인할 때는 `oc apply -k deploy/`로 적용할 수 있습니다.

`AUTH_MODE=none`으로 올릴 때는 `route.yaml`의 `haproxy.router.openshift.io/ip_whitelist` 주석을 풀거나,
Route를 빼고 `oc port-forward`로만 접근합니다.

## 권한

- SA `log-api`에 `team5` 네임스페이스 **RoleBinding** 두 개만 줍니다 (ClusterRoleBinding 없음).
  - `cluster-logging-application-view`: LokiStack 게이트웨이로 team5 애플리케이션 로그 읽기
  - `view`: Thanos Querier 테넌시 포트(9092)로 team5 지표 읽기
- frontend/backend와 달리 log-api는 `automountServiceAccountToken: true`여야 합니다 (SA 토큰이 업스트림 자격 증명).
- 다른 네임스페이스는 쿼리에도 들어가지 않고, 들어가더라도 게이트웨이와 테넌시 프록시가 거부합니다. 배포 후 확인 방법:
  ```bash
  TOKEN=$(oc create token log-api -n team5)
  curl -k -H "Authorization: Bearer $TOKEN" -G "$LOKI/loki/api/v1/query_range"        --data-urlencode 'query={kubernetes_namespace_name="openshift-monitoring"}'   # 403이어야 함
  ```

## 구현 메모

- **레벨 판정**: 앱이 남긴 `level`/`severity` → nginx 상태 코드 → 봉투(ViaQ)나 스트림 라벨의 레벨 → `info` 순서입니다.
  통계는 LogQL로 원본 레벨 값별로 센 다음, Go에서 같은 규칙으로 정규화해 합칩니다.
- **레벨 필터**: `info`가 빠진 필터(예: error만)는 LogQL에서 넉넉하게 거른 뒤 Go에서 정확하게 거릅니다.
  `info`가 들어가면 Go에서만 거르고 더 많이 가져와 페이지를 채웁니다. 최대 5번까지 다시 가져오므로 페이지가 덜 찰 수 있지만,
  그때도 `nextCursor`로 계속 넘길 수 있습니다.
- **커서**: "마지막 줄의 나노초 + 그 나노초에서 이미 넘긴 줄 수"를 base64로 담습니다.
- **ViaQ 봉투**: 저장된 줄의 `message`를 꺼내 `line_format`으로 바꾼 뒤 검색합니다. 검색어에 JSON이 이스케이프하는 문자(`"`, `\`)가 없으면
  봉투 단계에서 먼저 걸러서 빠르게 처리합니다.
- **지표**: 서비스마다 따로 질의하지 않고 `label_replace`로 파드를 서비스(`logapi_service` 라벨)에 매핑해서 지표 하나당 질의 하나로 끝냅니다.
- **인증(jwt)**: 데이터 백엔드가 로그인 때 발급한 HS256 JWT를 같은 `JWT_SECRET`으로 검증하고 `role`이 `admin`인지 확인합니다.
  토큰은 `Authorization: Bearer <jwt>` 헤더 또는 `auth_token` HttpOnly 쿠키로 받습니다. 헤더가 있으면 헤더만 검증하고 쿠키로 넘어가지 않습니다.
