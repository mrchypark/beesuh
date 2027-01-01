# Rhiza HA 실행

## 관리형 실행 모드

[배포 예제](../deploy/kubernetes/rhiza/)는 Go SDK v0.57.0과 별도 릴리스인 Operator·초기화 이미지 v0.1.8을 사용합니다.
오브젝트 스토리지는 빌드할 때 해당 공급자 태그(`s3`, `gcs`, `azure`)를 지정해야 합니다. S3 예제는 `go build -tags s3 ./cmd/beesuh` 또는 Docker 빌드 인자 `--build-arg RHIZA_OBJSTORE_TAGS=s3`를 사용하세요.

Rhiza Operator가 주입한 환경에서는 모든 Pod가 같은 클러스터의 voter로
동작합니다. voter 준비 상태와 업무를 실행할 권한은 별개입니다.

| 모드 | 제공하는 기능 |
| --- | --- |
| `-managed-passive` | 스키마 준비와 상태 확인만 수행 |
| `-managed-inbox` (기본값) | 운영자 인증, 소유권 인계, 작업 접수와 조회·접수 결과 복구 |
| `-managed-worker` | inbox 기능에 `OpenManaged` 기반 native 대화, 모델 호출, 선택적 브라우저 도구, 비동기 에이전트 작업 추가 |

`/managed/*` 호출에는 `Authorization: Bearer <operator-token>`을 사용합니다.
세 모드 모두 `-listen`이 필요합니다. inbox와 worker는 `-managed-token-file`도
필요합니다. 운영자 토큰은 사용자별 권한을 구분하지 않습니다. **worker도
inbox에 접수한 메시지를 자동 실행하지 않습니다.** 비동기 에이전트 작업은
native 런타임에서 별도로 관리합니다.

- 기본 worker에서는 운영자 토큰으로 `POST /v1/chat`을 호출하거나
  `POST /managed/dispatch`에 `{"workspace":"w","job_id":"job-1"}`을 보내
  접수한 작업을 비동기로 실행합니다. 202는 완료가 아닙니다.
- `-service-config`(worker 별칭 `-service`)와 `-providers`를 지정하면
  `/v1/*`에 기존 사용자 인증을 적용합니다. 이때 브라우저 도구와 dispatch는
  사용할 수 없습니다. 두 모드 모두 대화 요청에 `Prefer: respond-async`를
  지정할 수 있습니다.

## Rhiza v0.57.0: Embedded writer와 복구 경계

관리형 예제는 `automaticRecovery: "OFF"`이며 가드 복구를 구성하지 않습니다. 가드 복구를 별도로 구성할 때만 프로필 최상위에 `WriterImage`·`Service`·`Policy`를 함께 지정합니다. 기존 `GuardOnly` 필드는 사용하지 마세요.
아래 인계는 **기존 클러스터의 SQL 이력이 이어질 때만** 적용합니다.
voter 하나를 교체하는 절차로 정족수를 잃은 클러스터를 복구하지 마세요.

정족수를 잃거나 복구 세대가 바뀌면 업무 유입과 자동 재시도를 차단하고
기존 worker의 외부 접근도 차단하세요. 원본 CR UID, 복구 세대, 요청 원문과 ID,
확인한 슬롯과 영수증, 외부 처리 기록을 보존하세요. 새 CR UID로 같은 원문을
제출하면 다른 요청 ID가 만들어집니다. UID가 같아도 복구된 이력이 이전에
승인한 쓰기를 포함하는지 별도로 확인해야 합니다.

기존 세대의 쓰기 차단, 승인한 작업과 복구 데이터의 일치, 미확정 외부 호출의
처리 여부를 확인하기 전에는 인계·활성화·재전송을 중단하세요.
[이전 v0.40.0 통합 평가](rhiza-0.40.0-assessment.md)와
[격리된 수동 복구 시험 절차](../deploy/kubernetes/README.md#guarded-recovery)를 구분하세요.
시험용 Service에 복구 주석을 붙이면 원본 세대가 **영구 봉인**됩니다.
공유 환경에 적용하지 마세요. 자동 복구가 꺼져 있어도 이 수동 전환은 가능하며,
연속 재해 복구를 제공하지 않습니다. 전환 뒤에는 Service UID가 유지되고 CR UID가
바뀌어야 합니다. 이전 세대에서 강한 일관성 읽기와 쓰기가 모두 거부되는지,
새 세대의 voter 3개가 준비되고 기존 데이터가 보존됐는지 확인하세요.

## verify-restored

같은 클러스터 UID와 이력에서 제출 응답만 유실됐다면 원문 자체를
`POST /managed/recover`에 보내 원래 SQL 요청의 영수증을 확인합니다.
복구로 CR UID가 달라졌다면 **복구된 클러스터**의 inbox 또는 worker에
아래처럼 요청합니다. 인증에는 **Beesuh 운영자 토큰만** 사용합니다.
본문의 `token`은 인증 정보가 아니라 원래 업무 요청의 토큰입니다.

```http
POST /managed/verify-restored HTTP/1.1
Authorization: Bearer <beesuh-operator-token>
Content-Type: application/json

{
  "source_cluster_uid": "original-cr-uid",
  "intent": {
    "operation": "enqueue",
    "token": "admission-42",
    "owner": "original-pod-uid",
    "epoch": 4,
    "workspace": "w",
    "job_id": "job-42",
    "session_key": "session-7",
    "message": "상태 확인"
  }
}
```

제출 전에 별도로 보관한 **원본 CR UID**와 원문 전체를 사용하세요.
새 UID나 현재 owner·epoch로 바꾸지 마세요. 서버는 원래 요청 ID를 다시 계산해
복원된 토큰 원장(`managed_operations`)과 선형화 읽기로 대조합니다.
`enqueue`는 같은 ID의 작업 행(`managed_inbox`)에서 workspace, job ID,
session key, 메시지도 확인합니다. `handoff`는 원장만 확인하며 현재 소유권을 증명하지 않습니다.

HTTP 200의 `{"request_id":"<원본 요청 ID>","state":"restored"}`는 복원된 기록이
일치한다는 뜻입니다. SQL 커밋 영수증이나 작업 실행·외부 처리 완료의 증거가 아닙니다.
기록 누락·불일치나 조회 실패로 HTTP 503이 반환되면 미확정 상태로 유지하세요.
**이 읽기 전용 조회의 어떤 결과도 재제출 권한을 주지 않습니다.**

## 소유권 인계

1. [worker 설정](../deploy/kubernetes/README.md#native-worker-deployment)으로
   voter를 준비합니다. 3개 Pod의 Ready 상태와 voter 3개 구성
   (CR에 `appliedVoterCount`가 없으면 복구 완료 기록의 `finalVoterIDs`), 서로 다른
   Pod에서의 선형화 읽기를 각각 확인합니다. 업무 요청은 개별 Pod로 보냅니다.
2. `GET /managed/owner`로 현재 owner와 epoch를 읽습니다. 기존 소유자가 있으면
   새 요청을 차단하고 **기존 Pod**에 현재 값(예: `{"owner":"old-pod-uid","epoch":1}`)으로
   `POST /managed/drain`을 호출합니다. HTTP 204는 로컬 업무 종료를 뜻합니다.
   진행 중인 요청은 취소될 수 있으므로 외부 호출 결과도 별도로 확인합니다.
   이전 프로세스가 계속 실행될 가능성이 있으면 인계를 중단합니다.
3. [v0.37.0의 handoff 원문 예시](rhiza-0.37.0-assessment.md#staged-managed-inbox-not-job-execution)에
   따라 요청 원문과 클러스터 UID를 Pod 밖에 영구 보관하고 **새 Pod**에
   `POST /managed/submit`을 보냅니다. 최초에는 owner가 빈 문자열이고 epoch는
   0입니다. 그 외 worker 인계 요청에는 2단계 확인을 마친 뒤
   `X-Beesuh-Handoff: drained-and-reconciled` 헤더를 정확히 하나 넣습니다.
   [HTTP 처리 코드](../cmd/beesuh/managed_inbox.go)는 누락·중복·값 불일치 시
   428을 반환합니다. 최초 설정과 inbox 전용 모드, 복구 요청에는 필요 없습니다.
   응답이 불확실하면 재제출하지 말고 같은 원문으로 `POST /managed/recover`를
   호출합니다. 확정 전에는 업무를 활성화하지 않습니다.
4. 새 Pod에서 다시 읽은 owner가 해당 Pod UID인지, epoch가 1 증가했는지
   확인합니다. 새 값으로 `POST /managed/activate`를 호출합니다.
   최초 활성화 본문 예시는 `{"owner":"new-pod-uid","epoch":1}`입니다.
   HTTP 204 이후에만 업무 요청을 보냅니다. 활성화하면 비동기 작업도 시작됩니다.
   `GET /`의 `active`는 로컬 상태이며 소유권의 증거가 아닙니다.
5. 소유권 확인에 실패하면 worker가 멈출 수 있습니다. 재시작만으로 활성화되지
   않습니다. 소유권과 미확정 작업을 다시 확인한 뒤 같은 소유자라면 현재
   epoch로 활성화하고, Pod UID가 바뀌었다면 인계부터 진행합니다.

DB의 owner·epoch 검사는 이미 전송한 모델 요청이나 브라우저 동작을 취소하지
못합니다. Pod 삭제나 Lease 만료만으로 안전한 승계를 판단하지 마세요.
결과가 불명확한 작업은 외부 기록과 대조하고, 중단된 비동기 작업이
`blocked` 상태라면 중복 실행 여부를 확인하기 전에는 다시 실행하지 마세요.

관리형 배포 자산은 [`deploy/kubernetes/rhiza/`](../deploy/kubernetes/rhiza/)를
참고하세요. 과거 v0.37.0으로 Kiri 단일 노드에서 [inbox 복구](kiri-beesuh-verified-2026-12-15.md)와
[활성 worker 교체·수동 승계](kiri-beesuh-worker-2026-12-15.md)를 별도로 확인했습니다.
[모델 호출 중 장애 시험](kiri-beesuh-inflight-2026-12-15.md)에서는 이전 작업이
복구 전 `running`, 명시적 `POST /managed/worker/recover` 후 `interrupted`로
조회됐습니다. 이는 외부 처리 취소를 보장하지 않습니다. 수신처의 기록부터
대조하고 같은 작업을 자동 재전송하지 마세요.
기존 `deploy/kubernetes/`의 direct 구성과
`deploy/kubernetes/operator/`의 browser 구성은 Rhiza managed inbox 배포가
아닙니다. 새 managed 배포는 격리된 namespace와 스토리지, 일치하는 공유
CRD 및 권한과 watcher 범위를 관리자와 확인한 뒤 별도로 준비해야 합니다.
공유 CRD, 다른 operator 또는 기존 bucket을 변경하지 마세요.

아래의 `-rhiza-env` 예시와 테스트는 **direct 업무 runtime**에 관한 과거
검증 자료이지 managed worker·inbox·passive의 설치나 HA 검증 절차가 아닙니다.
여러 direct 업무 worker를 같은 클러스터에 동시에 연결하지 마세요.

## Direct runtime (운영 HA 미검증)

Beesuh는 Rhiza Go SDK의 다중 voter 구성을 사용할 수 있습니다. 기본 실행은
단일 embedded voter이며, HA는 `-rhiza-env`로 `RHIZA_*` 환경을 읽거나 Go
호스트가 `beesuh.Options.Storage`를 전달할 때만 켜집니다.

HA에는 다음 조건이 필요합니다.

- 3–64개의 voter와 서로 다른 `NodeID`, `PeerAddr`, `PeerToken`
- 노드별 독립 DataDir. Beesuh의 `runtime.lock`은 한 DataDir의 단일 writer를
  보호하므로 여러 Pod가 같은 볼륨을 공유하면 안 됩니다.
- 공유 S3-compatible, GCS 또는 Azure Blob 오브젝트 스토리지
- `before-ack` durability와 모든 노드에서 동일한 `ClusterID`/membership
- Pod 사이에서 접근 가능한 QUIC peer 주소와 고유 peer identity

CLI에서는 `RHIZA_CLUSTER_MEMBERS`에 각 voter의 `node_id`, `url`, `peer_url`,
`public_key`를 넣고, 각 프로세스에 해당 노드의 `RHIZA_NODE_ID`,
`RHIZA_PEER_ADDR`, `RHIZA_PEER_TOKEN`을 지정합니다. Beesuh는 `-data-dir`을
Rhiza DataDir의 부모로 사용하며, 실제 Rhiza DataDir은 그 아래 `rhiza`입니다.

```sh
beesuh \
  -rhiza-env \
  -data-dir /var/lib/beesuh/node-1 \
  -backend native -providers /config/providers.json \
  -listen 0.0.0.0:8080
```

`RHIZA_CLUSTER_MEMBERS`와 `RHIZA_PEER_TOKENS`에는 모든 voter의 공개 정보와
각 노드의 private peer token을 넣습니다. 오브젝트 스토리지 자격증명은
운영자의 Secret/파일 주입 경로로 제공하고 Beesuh 실행 기록이나 모델 provider
설정에 넣지 마세요.

검증용 S3 테스트는 다음 환경이 있을 때만 실행됩니다.

```sh
BEESUH_HA_S3_ENDPOINT=127.0.0.1:9000 \
BEESUH_HA_S3_BUCKET=beesuh-ha \
BEESUH_HA_S3_ACCESS=... \
BEESUH_HA_S3_SECRET=... \
go test -tags s3 -run '^TestHAThreeVotersReplicateAndSurviveOneNodeLoss$' .
```

이 테스트는 3-voter 복제, 한 voter 종료 뒤 남은 2-voter quorum의 쓰기와 읽기를
검사합니다. 실제 Kubernetes/CSI, managed operator bootstrap, 혼합 버전 HA,
rolling upgrade는 별도 운영 검증이 필요합니다.
