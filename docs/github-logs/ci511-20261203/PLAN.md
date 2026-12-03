# S04 고정 Bun·PNPM 공급의 일시 연결 실패 회복 계획

- 상태: 공급 경계 교정·로컬 검증 PASS, hosted 실행 전 후보 고정 완료.
- 실행 구분: 실패 재시도. 2026-12-02 #502(`46833599202`/attempt 1)의 최초 Bun 공급 연결 exit 28에 대한 분류된 회복을 검증한다. 2026-12-02 #503(`46902081701`/attempt 1)은 17/17 성공했으므로 같은 소스의 무교정 재실행을 성공 증거로 만들지 않는다.
- 오늘 재시도: 0. 2026-12-03 KST 이번 실행 전 실패 재시도 ID·attempt 없음. #502→#503은 전일의 1회이며 이번 교정의 첫 hosted 검증은 아직 시작하지 않았다. 연속 실패 2회 정지선에 도달하지 않았다.
- 현재 소스: S04 격리 브랜치 `773c3fc6` 위 코드 후보 `26b4d8928685c80f841adb5903a31d53d4fda792`; 기준선 제품·시험 입력·지원·15초 연결/120초 공급·job 한도는 변경하지 않는다. 원 개발 작업 트리는 건드리지 않는다.

## 최초 오류·인과·되돌림 대안

#502의 최초 오류는 2026-12-02 07:48:59.442 UTC Bun 고정 아카이브 첫 공급 명령에서 `curl: (28) Failed to connect to github.com port 443 after 15003 ms: Timeout was reached`이다. 보존 원본 ZIP SHA-256은 `b8f8c3672f6fa8e05631bc7b817f6f7c042a268d91de87a6c2efc1dffe08e338`. 그 뒤 materialize와 Bun 실제 시험은 미도달, 정리 상태는 원본 exit28을 보존했다. 주소는 적어도 하나 얻었으나 DNS 시간·선택 IP·SYN/경로와 물리적 장애 주체는 미계측이다. #503의 새 러너에서는 같은 요청이 성공했다. [근거](../ci509-20261202/BUN-FIRST-FAILURE.md).

#501과 #502의 CI 공급 스크립트·lock·workflow는 동일하다. `e5c41bbc`의 제품 반입 정리 변경을 되돌려도 이 호스트 `curl` 연결 단계에는 영향이 없다. 선택지: (1) 관련 변경 되돌림/축소 — 공급 경로에는 해당 diff가 없어 실패를 설명하지 못함, (2) 무교정 재실행 — 일시 성공만 얻고 재발 방지 없음, (3) 고정 신원·총 예산 안의 제한 회복과 작업 내 검증 캐시 — 이번 범위. 당시 단일 러너의 DNS 소요·선택 IP·패킷은 로그에 없고 종료된 러너에서 복원할 수 없다. 물리적 방아쇠를 추정해 해결했다고 주장하지 않고, 재현된 *단발 연결 실패가 전체 검증을 중단하는 경로*를 교정한다.

오답노트 `ci.md` L06(워크플로 연결), L17(CI 공급 입력 누락), CI483의 제한된 HTTP 헤더 회복, INDEX의 최초 오류·신원 캐시 규칙을 대조했다. L06/L17의 정확한 연결 검증 방식을 적용한다. 제품 Go HTTP 헤더 지연 회복과 Ubuntu APT 503 대안은 이번 호스트 `curl` 연결 오류와 단계가 달라 재사용하지 않는다. 이전 성공의 네트워크 정상 상태를 #502의 물리 원인 증거로 쓰지 않는다.

## 기준선 기능 대조

| 기능 | 마지막 성공 | 이번 후보에서 보존할 결과 |
| --- | --- | --- |
| 일반 Required·Bun/PNPM 실제 소비자 | #501·#503 일반 PR 17/17; #503 Bun native/project/program·PNPM 실제 소비자 PASS | 같은 제품·시험 명령·profile·입력·한도. 로컬 공급 두 종류와 materializer PASS, 전체 hosted 소비자는 이번 실행에서 확인 |
| PyTorch CPU·cu126·cu130·cu132 ALLOW 설치 | CI448 일반 CPU·CI449–451 전용 CUDA; S04 `e5c41bbc` 로컬 CPU 574.82초·cu126 2313.68초·cu130 2183.89초·cu132 1932.79초 PASS | `92345c4c..현재` 제품 `internal/` 및 lock diff 0, CUDA/CPU 입력·시험 파일 수정 0. 네 profile 실물 결과는 같은 제품 소스의 선행 근거로만 재사용; 이 CI 공급 변경의 hosted 직접 검증은 아님 |
| Go gRPC 41모듈 4분 | CI448; S04 `e5c41bbc` 로컬 204.46초 PASS | Go 제품·시험·lock 변경 0, 기존 4분 한도 불변. 선행 실물 결과를 같은 소스 범위에만 재사용 |
| CI448 일반 126시험·Linux 134.4분 | CI448 `358adf9` 일반 PR 부모 126 PASS·SKIP0, 이후 #503 일반 PR 17/17 | 로컬 이번 `scripts/check` 전체·Quick PASS, 제품 시험 변경 0. Required·Linux 8 leg·각 120분 불변; 원격의 전체 결과는 실행 후 별도 판정 |

## 이번 변경의 좁은 범위

- 고정 Bun/PNPM 공급 네 호출처(CI 두 스크립트, release build 두 호출)를 전수 대조한다. 동일 lock의 URL·size·SHA를 사용하며 archive materializer/NOTICE/서명 검증은 유지한다.
- `curl -q`로 숨은 curlrc 입력을 끄고 HTTPS·HTTPS redirect·15초 연결·120초 **총 공급 예산**·최대 파일 크기를 유지한다. 첫 성공은 즉시 종료한다. 최초 실패 중 연결 단계 exit28만 제한적으로 새 임시 파일에서 재시도한다. 실패 원문·시도 번호·전송 단계만 비밀 없이 보존한다. HTTP status, 무결성/서명 실패, 정리 실패는 재시도하지 않는다.
- 작업 내 고정 SHA 캐시는 비권위 입력이다. 매 사용 시 크기·SHA를 검사하고 materializer의 기존 검증을 다시 거친다. 오염 시 원본 bytes를 버리고 고정 URL로 다시 공급한다. 첫 공급은 캐시 미스일 수 있으므로 재시도 경로가 필요하다. 원격 Actions 캐시/새 job은 이 첫 국소 교정의 검증 결과와 비용을 보고 별도 결정한다.
- 기존 `scripts/check` 검증기가 새 공급 owner와 호출 연결을 검사하도록 바꾼다. 실제 네 호출처 누락/조건 우회가 실패하는 회귀를 둔다.

전수 검색: `rg '(bun_tool.archive|pnpm_tool.archive|bun_url|pnpm_url|bun-linux-x64.zip|pnpm-linux-x64.tar.gz)' .github scripts`에서 네 기존 네트워크 호출은 `ci-bun-runtime.sh`, `ci-pnpm-runtime.sh`, release build의 Bun·PNPM으로 확인했다. 모두 단일 공급 owner를 호출한다. 새 CI prefetch는 동일 owner의 추가 호출이며 작업 내 캐시를 검증해 이후 소비자의 두 번째 GET을 피한다. `update-runtime`의 기존 materializer, lock 생성기, 제품 경로는 변경 0이다. Release Build는 태그 전용이고 이번 PR CI가 실행하지 않으므로 정본 workflow 검사와 로컬 실물 materializer까지만 증명한다.

## 로컬 RED→GREEN 및 hosted 판단

- 교정 전 [동일 경계의 기존 replay](../ci509-20261202/bun-fault-replay.log)는 첫 connect exit28에 단발 실패·materializer 미도달을 확인했다. 교정 뒤 `go test ./scripts/check -run '^TestCIRuntimeSupplyFailureRecoveryAndCache$' -count=1` PASS(4.375초): fake curl 첫 연결 실패→시도 2 성공, 두 번 모두 실패는 exit28, HTTP 503은 재시도 0, 다른 bytes·오염 캐시 거부, 강제 총 제한 1초에서 exit124·부분 출력/캐시 정리. 연결 원문은 보존하고 signed redirect 토큰은 로그에서 제외한다.
- `bash -n scripts/ci-runtime-supply.sh scripts/ci-bun-runtime.sh scripts/ci-pnpm-runtime.sh`, `git diff --check`, `go test ./scripts/check -count=1`(최종 19.969초), `GOCACHE=/tmp/haa-ci511-driver-go-build HELOX_TOOL_CACHE=/tmp/haa-ci511-quality-tools go run ./scripts/check workflow`, `go run ./scripts/check docs` PASS. 정확 Go 1.27.4 도구로 actionlint를 bootstrap한 뒤 workflow 검사를 실행했다. 첫 Quick은 제한 샌드박스가 `listen udp4 ... socket: operation not permitted`와 Unix `setsockopt: operation not permitted`로 기본 테스트의 소켓을 막아 FAIL했다. 같은 후보·명령을 승인된 일반 실행 환경에서 다시 수행해 canonical Quick PASS(exit 0); 제품/시험을 수정하지 않았다. 실패 때 기존 `curl -V` 진단이 빠지는 것도 최종 감사에서 발견해 공통 owner에 복원했다. 새 시험의 첫 버전은 해시 불일치에도 curl 버전을 요구해 FAIL했으나, 이는 네트워크 실패가 아니므로 그 기대를 네트워크 오류에만 좁혔다. 표적 4.302초·전체 패키지 19.969초와 정본 workflow·docs 재검사 PASS. Quick 이후 변경은 이 실패 진단과 시험 기대뿐이므로 Quick 전체를 반복하지 않는다.
- 현재 네트워크의 실제 Bun 1.4.4 ZIP 51,794,595 B/SHA `bf8ccbfb2b0b80159e0f9a6d15c55317add8077534dbc6130a3edb52fccb395c`를 새 owner로 시도 1회 공급하고 기존 materializer의 native 107,308,936 B/SHA `10702245766b225e70bbf6235fd6b47214fd94b4760d00ffaed8ab0df57ac235`·NOTICE를 확인했다. 실제 PNPM 12.15.0 archive 25,369,328 B/SHA `55b5ed0092bd11176c1669598e231ae52e7cedac59de6efd0d415730f37d0598`도 시도 1회 2.56초, 기존 materializer의 native 57,822,504 B/SHA `8cca52dc2aab0081ac153a3c7ad36224cd72b6d7cfea413746b7b97f6a3d8942`·NOTICE PASS, 두 번째 공급은 검증 캐시에서 0.08초. 이는 현재 호스트의 정상 공급 증거이지 #502 과거 경로 또는 GitHub runner 회복 증거는 아니다.
- 이번 hosted CI에서만 얻는 정보: 변경된 공급 owner가 Ubuntu runner에서 실제 Bun/PNPM 아카이브를 취득하고 기존 후행 native·프로젝트 소비자가 통과하는지. 실패 유도 실험은 로컬 fixture가 소유한다. 태그 전용 Release Build의 원격 실행은 이번 검증에 포함하지 않는다.
- #503 `46902081701`의 GitHub Actions API 실제 완주 시간 기준 job 예산(초): Bun `2389 + 120×1.3 = 2545 ≤ 7200`, PNPM `2632 + 120×1.3 = 2788 ≤ 7200`. 추가 공급 상한 120초를 로컬 정상 2.56초 대신 보수적으로 사용했다. 다른 여섯 Linux leg는 변경 조건이 false여서 각각 `npm-core 2476`, `uv 2082`, `requirements 2345`, `pipx 1785`, `go-cargo-tf 1858`, `exec-py 2379 + 0 ≤ 7200`. Quick `340 + 19.827×1.3 = 365.78 ≤ 900`(변경 검사 패키지 전체 시간을 추가 비용 상한으로 간주). 다른 job은 변경 공급 step 미실행이며 #503 완주/기존 한도: corpus `61≤900`, Docs `24≤300`, Vulnerability `137≤900`, Observer `299≤1500`, Minimum Go `236≤600`, macOS `240≤1200`, Security `163≤900`, Required `20≤300`. Release Build 태그 전용은 이번 실행 대상이 아니고 두 공급 요청 각각 기존 120초 안에서 검사된다.
- 코드 후보 commit/tree: `26b4d8928685c80f841adb5903a31d53d4fda792` / `b1ec51731aed2d9d8c5e361206a859331aaade5f`. 의도된 변경은 workflow 2개, CI 공급 shell 3개, `scripts/check` 11개 총 16개이며 제품 `internal/`, Go/lock, 시험 입력, 한도 diff 0. 원격 브랜치는 실행 전 `92345c4c81254d798e9aa7a5a5222af83110d7b0`임을 `git ls-remote`로 확인했다. 이 계획 문서만 별도 커밋한 뒤 같은 브랜치를 **한 번** push한다. 실물 공급의 현재 호스트와 runner 환경 차이는 hosted 결과로만 판정한다. 진행 중 추가 push/rerun을 하지 않고 terminal 결과·최초 실패를 확인한다.

## C02 임시 자료 정리

- 공식 Go 1.27.4를 기본으로 확인한 뒤 불필요한 이전 `/home/winamp/.local/go`(1.27.3, 약 283 MB)를 사용자 지시에 따라 제거했다. 활성 `/home/winamp/.local/go1.27.4`와 `go/gofmt` 링크는 유지했고 `go version`에서 1.27.4를 재확인했다.
- 이번 실물 공급의 전용 Bun·PNPM 아카이브/검증 캐시/반출 사본 두 디렉터리 319,477,315 B를 실물 SHA·materializer 결과를 기록한 뒤 제거하고 경로 부재를 확인했다. Quick 검증 뒤 전용 Go 컴파일 캐시(사전 측정 371,969,839 B), 도구/모듈 캐시(5,187,351,325 B), Quick 로그(1,354 B)도 제거했다. Go 모듈 디렉터리의 읽기 전용 모드로 첫 `rm`이 일부 거부되어 작업 전용 디렉터리에만 소유자 쓰기 권한을 복원하고 재삭제했다. 작업 전용 다섯 경로 모두 부재 확인; 사전 측정 합계 5,878,799,833 B 회수, 사용자 Go 설치·공유 캐시는 유지했다.
