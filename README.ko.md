# CtxVault

**컨텍스트를 조각으로 나눠 로컬에 저장하고, 주소만 쓰고 계신 DB에 매핑하는 저장소입니다.**

[웹사이트](https://snclabs.github.io/ctxvault/) · [English](README.md)

CtxVault는 컨텍스트(프롬프트, 문서, 대화 기록, 그 밖의 모든 바이트)를 조각으로
나누어 각 조각을 내용 주소로 로컬 디스크에 저장하고, DB에는 **주소**만
기록합니다. 주소 목록 전체는 하나로 조합되어 **컨텍스트당 레코드 하나**로
저장됩니다. Oracle, PostgreSQL, MySQL, MariaDB, SQL Server,
SQLite, Redis, MongoDB, Cassandra, DynamoDB, Elasticsearch 등을 지원합니다.
테이블·컬렉션·인덱스·키 이름은 DB마다 규칙에 맞게 자동으로 정해지고, 없으면
만들어집니다. 클라이언트는 HTTP 또는 HTTPS로 접속합니다.

![CtxVault 구조](docs/images/architecture.ko.svg)

## 왜 주소만 저장하나

- **DB가 작고 빠르게 유지됩니다.** 행 하나에는 수 KB의 본문이 아니라 56자 주소가
  들어갑니다. 큰 컨텍스트가 운영 중인 DB의 테이블·복제·백업을 키우지 않습니다.
- **같은 조각은 한 번만 저장됩니다.** 주소가 바이트의 SHA-256이므로, 천 개의
  컨텍스트가 같은 문단을 써도 파일은 하나입니다.
- **읽을 때마다 검증합니다.** 조각을 돌려주기 전에 주소와 대조하고, 손상된
  파일은 돌려주지 않고 오류로 알립니다.
- **재시작해도 그대로입니다.** 조각 파일, 주소, 노드 ID가 재시작 후에도
  유지되고, 매핑은 DB에 있습니다.

![무엇이 어디에 저장되나](docs/images/storage-flow.ko.svg)

## 이런 곳에 잘 맞습니다

| 용도 | CtxVault가 하는 일 |
|---|---|
| 긴 프롬프트·시스템 지시·도구 출력을 보관하는 LLM 애플리케이션 | 한 번 저장하고 ID로 정확한 바이트를 돌려주며, 반복되는 문단은 컨텍스트끼리 공유 |
| 대화·에이전트 메모리 | 턴이나 메모리 블록 하나가 컨텍스트 하나. 네임스페이스별 목록·버전·삭제 |
| RAG 문서 저장 | 문단 하나가 조각 하나 — 같은 문단은 어느 문서에서든 같은 주소. 지도는 DB에, 본문은 디스크에 |
| 사용 DB가 정해진 조직 (Oracle, SQL Server 등) | 그 DB를 매핑에 쓰되 큰 데이터는 넣지 않음 |
| 여러 노드 배포 | 노드마다 자기 조각을 보관하고, 없는 조각은 주소로 다른 노드에서 받아 검증 |

저장 계층입니다. 임베딩·순위 매기기·의미 검색은 하지 않습니다.

## 지원 DB

| 종류 (`kind:`) | 함께 쓰는 제품 | 드라이버 | 실서버 검증 |
|---|---|---|---|
| `postgres` | CockroachDB, YugabyteDB, TimescaleDB, AlloyDB, Aurora PostgreSQL | pgx | **PASS** — PostgreSQL 17, 18 |
| `mysql` | MariaDB, TiDB, Percona, Aurora MySQL | go-sql-driver/mysql | **PASS** — MySQL 8.4, MariaDB 11.8 |
| `oracle` | — | go-ora (순수 Go, 클라이언트 설치 불필요) | **PASS** — Oracle Database 23ai Free |
| `sqlserver` | Azure SQL | go-mssqldb | **PASS** — SQL Server 2022 |
| `sqlite` | — | modernc.org/sqlite (순수 Go) | **PASS** |
| `redis` | Valkey, KeyDB, Dragonfly. 단일·클러스터·센티널 | go-redis | **PASS** — Redis 8, Valkey 8 (단일 구성) |
| `mongodb` | DocumentDB, Cosmos DB(Mongo API), FerretDB | mongo-driver | **PASS** — MongoDB 8.0 |
| `cassandra` | ScyllaDB | gocql | **PASS** — Cassandra 5.0, ScyllaDB 6.2 |
| `dynamodb` | DynamoDB Local | 내장 HTTP 클라이언트 (자체 요청 서명) | **PASS** — DynamoDB Local (AWS 서비스 자체는 아님) |
| `elasticsearch` | OpenSearch | 내장 HTTP 클라이언트 | **PASS** — Elasticsearch 8.17, OpenSearch 2 |

"PASS"는 백엔드 계약 테스트(`internal/app/contract_test.go`: 자동 생성, 조각
1,201개짜리 컨텍스트 왕복, 조각 5만 개와 문장 지문 2만 개짜리 컨텍스트, 새 버전·이전
버전, 목록, 참조, 삭제, 노드 등록, 두 가지 테이블 배치), 동시 작성자 16개 테스트,
겹침 조회·관련 컨텍스트 테스트를 해당 종류의 실제 서버로 돌렸다는 뜻입니다. 서버는
수동 CI 워크플로가 컨테이너로 띄웁니다([docs/evidence](docs/evidence/README.md)).
"함께 쓰는 제품"의 나머지는 같은 프로토콜을 쓰지만 직접 돌리지는 않았습니다.
`CTXVAULT_TEST_<KIND>_DSN=...`으로 같은 테스트를 직접 돌릴 수 있습니다
([docs/databases.md](docs/databases.md)).

## 빠른 시작

```bash
sh scripts/build.sh                      # 또는 go build ./cmd/ctxvault
dist/host/ctxvault init --dir ./vault    # 설정과 토큰 생성. 매핑은 SQLite
dist/host/ctxvault serve --config ./vault/ctxvault.yaml
```

```bash
TOKEN=$(cat vault/secrets/app.token)
curl -H "Authorization: Bearer $TOKEN" -H "Content-Type: text/markdown" \
     -X PUT --data-binary @notes.md http://127.0.0.1:8080/v1/contexts/default/notes
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/v1/contexts/default/notes          # 원본 바이트
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/v1/contexts/default/notes/manifest # 주소 목록
```

다른 DB를 쓰려면 `ctxvault init --dir ./vault --kind postgres --dsn 'postgres://…'`
후 `ctxvault check --config ./vault/ctxvault.yaml --connect`를 실행하면 테이블을
만들고 이름을 보여 줍니다. 모든 종류의 설정 예시는 [configs/examples](configs/examples)에
있습니다.

### Docker, Compose, Kubernetes, 서비스

| | |
|---|---|
| Docker | `docker build -t ctxvault:0.2.0 .` — root가 아닌 사용자로 실행, 조각은 `/var/lib/ctxvault` 볼륨에 |
| Compose | [deploy/compose](deploy/compose): CtxVault와 프로필별 DB(`--profile postgres`, `mysql`, `oracle`, `mongodb` 등) |
| Helm | [deploy/helm/ctxvault](deploy/helm/ctxvault): 복제본마다 볼륨을 갖는 StatefulSet, 고정 노드 ID, TLS Secret으로 HTTPS |
| systemd / launchd / Windows | [deploy/systemd](deploy/systemd), [deploy/launchd](deploy/launchd), [deploy/windows](deploy/windows) |

Linux·macOS·Windows(amd64, arm64)용 바이너리를 C 컴파일러 없이 빌드합니다
(`sh scripts/build.sh --all`).

## DB 드라이버와 버전

드라이버는 바이너리에 포함됩니다. 버전을 고르거나 드라이버를 뺄 수 있습니다.

```bash
sh scripts/drivers.sh list                          # go.mod의 현재 버전
sh scripts/drivers.sh versions postgres             # 고를 수 있는 버전
sh scripts/drivers.sh set postgres v5.12.0 redis v9.17.0 && sh scripts/build.sh
ctxvault drivers                                    # 이 바이너리에 든 버전
sh scripts/build.sh --tags "no_oracle no_sqlserver" # 해당 드라이버를 뺀 작은 바이너리
docker build --build-arg DRIVER_VERSIONS="postgres=v5.12.0" .
```

백엔드 설정에 `driver_version: v5.12.0`을 적으면 다른 버전이 든 바이너리는 시작을
거부합니다. 자세한 내용: [docs/drivers.md](docs/drivers.md)

## 테이블·키 이름

이름은 백엔드별 템플릿(기본 `{prefix}_{object}`, `per_namespace: true`면
`{prefix}_{namespace}_{object}`)으로 만들고 DB 규칙에 맞게 정리합니다. Oracle은
대문자·최대 30자, Cassandra는 48자, PostgreSQL은 63자, 검색 인덱스는 소문자이며,
긴 이름은 해시 접미사를 붙여 서로 겹치지 않게 합니다. `auto_create: true`(기본값)면
시작할 때 없는 객체를 만들고, 같은 이름이라도 CtxVault가 만들지 않은 객체에는 쓰지
않고 거부합니다.

## 주소가 하나라도 겹치는 컨텍스트를 모두 조회

컨텍스트로 저장하고, 컨텍스트로 조회하고, 결과도 컨텍스트로 받습니다.

```bash
ctxvault put team policy --file policy.md                 # 컨텍스트 저장
ctxvault lookup --file draft.md                           # 컨텍스트로 조회 → 관련 컨텍스트 전부
ctxvault related team policy                              # 저장된 컨텍스트와 관련된 컨텍스트 전부
ctxvault lookup --address cv1_7f3k… --address cv1_m9ad…   # 주소로 조회
```

텍스트는 문단 하나를 조각 하나로 나눕니다. 그래서 같은 문단은 앞뒤에 무엇이 있든
같은 주소를 갖습니다. 여기에 더해 컨텍스트마다 문장별 지문(문장 지문)을 주소
묶음에 함께 담으므로 **문장 하나만 같아도** 관련 컨텍스트로 잡히고, 어떤 문장이
같은지도 결과에 나옵니다. 컨텍스트가 많을 때는 `lookup.cache_ttl`로 조회를
메모리에서 처리할 수 있습니다(2만 개에 약 10ms).

`POST /v1/lookup`은 조회한 주소 중 **하나라도** 주소 묶음에 들어 있는 컨텍스트를
**모두**, 컨텍스트 원문 그대로 돌려주고, 각 컨텍스트가 어떤 주소를 공유하는지도
알려 줍니다. 주소 하나는
`GET /v1/chunks/{address}/contexts`로 조회할 수 있습니다.

노드 내부에는 주소를 이름으로 한 조각만 있고, 주소를 조합한 묶음은 매핑 DB에만
있습니다. 그래서 조각 저장소 안에 SQLite 매핑 파일을 두면 거부합니다.

## 다른 기기로 쉽게 이전

저장소는 파일 하나로 옮겨집니다. `ctxvault export --out vault.cvb`는 조각(주소별)과
모든 컨텍스트의 주소 매핑을 한 파일에 담고, 다른 기기에서
`ctxvault import --in vault.cvb`를 실행하면 조각마다 주소를 대조해 검증한 뒤 그
기기의 DB에 기록합니다. DB 종류가 달라도 됩니다(PostgreSQL → Oracle, Redis →
MongoDB). 같은 DB를 계속 쓴다면 데이터 폴더만 복사하면 되고, 노드 ID도 함께
따라갑니다. 자세한 내용: [docs/operations.md](docs/operations.md#moving-to-another-machine)

## 지정한 호스트만 접근

```yaml
server:
  access:
    allow: ["10.20.0.0/16", "10.0.4.21", "app1.corp.internal"]
    trusted_proxies: ["10.0.0.10"]     # 로드밸런서가 있다면 그 주소
```

목록에 없는 주소에서 온 요청은 토큰을 확인하기도 전에 403으로 거부합니다. 호스트
이름은 1분마다 다시 조회합니다. 로드밸런서 뒤에서는 연결이 등록된 프록시에서 왔을
때만 `X-Forwarded-For`로 클라이언트 주소를 판단하므로 주소를 속일 수 없습니다.
`health_from_anywhere: false`로 두면 다른 주소의 연결은 TLS 핸드셰이크 전에
끊습니다.

주소만 저장하는 매핑과 함께 쓰면 내용이 비공개로 유지됩니다. 외부 DB에는 본문이
없고, 본문은 허용한 호스트에게만 전달됩니다.

**키 기반 주소.** `storage.address_key`(`ctxvault init`이 만들어 둠)를 쓰면 주소가
조각의 단순 SHA-256(`cv1_…`)이 아니라 그 키로 만든 HMAC-SHA256(`cvk_…`)이 됩니다.
외부 DB를 보는 사람은 주소를 재현할 수 없으므로, 문단을 짐작해 해시로 대조하는
방식의 확인이 불가능합니다. 컨텍스트를 공유하는 모든 노드는 같은 키를 써야
합니다. 키는 나중에 도입하거나 바꿀 수 있습니다. `ctxvault readdress --apply`가
기존 컨텍스트의 주소를 새 키로 다시 만들고, 다른 키로 만든 번들도
`storage.previous_address_keys`에 그 키를 적어 두면 가져올 때 자동 변환됩니다.

## 자원 제한과 보안

`limits.max_body_bytes`, `limits.max_chunks`, `limits.max_concurrent_requests`,
`storage.max_bytes`(디스크 한도), DB별 연결 풀 크기와 타임아웃, 그리고 컨테이너·
systemd·Kubernetes 자원 제한을 설정할 수 있습니다. 토큰에는 역할(read, write,
admin)이 있고, HTTPS는 TLS 1.2/1.3, 클라이언트 인증서, 재시작 없는 인증서 교체를
지원합니다. [docs/configuration.md](docs/configuration.md), [SECURITY.md](SECURITY.md)

## 문서

[API](docs/api.md) · [설정](docs/configuration.md) · [DB](docs/databases.md) ·
[드라이버](docs/drivers.md) · [운영](docs/operations.md) · [변경 이력](CHANGELOG.md)

## 버전

`VERSION` 파일이 릴리스 번호입니다. HTTP API(`/v1`), DB 스키마, 조각 파일 형식,
설정 형식은 각자 버전 번호가 있고 `GET /v1/version`으로 확인할 수 있습니다. 더 새
스키마로 기록된 DB는 거부합니다.

## 라이선스

Apache License 2.0. 서드파티 모듈과 라이선스: [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)
