# S04 CI #504 macOS 공급 주입 시험의 OS 범위 교정 계획

- 상태: #504 terminal 확인, 후속 hosted 실행 미시작.
- 실행 구분: 실패 재시도. 대상 [CI #504](https://github.com/rahoney/heliopause/actions/runs/47042571963) `47042571963`/attempt 1, PR #44 head `9b17b199`, checkout merge `c6224d8`.
- 오늘 재시도: 1. 2026-12-03 KST 사용 실행: #504 `47042571963`/attempt 1(05:26 UTC 시작). #503 `46902081701`/attempt 1은 이전 날의 성공이다. 이번 계획의 실행 ID·attempt는 시작 후 기록한다. #504가 첫 연속 실패이며 두 번째 연속 실패가 나오면 추가 CI를 멈춘다.

## 첫 오류·인과·선택지

[macOS job `144034324691`](https://github.com/rahoney/heliopause/actions/runs/47042571963/job/144034324691)의 정본 platform 기본 시험에서 2026-12-03 05:32:01 UTC `scripts/check/ci_runtime_supply_test.go:21`이 `exec: "timeout": executable file not found in $PATH`로 처음 실패했다. 뒤의 같은 테스트 다섯 하위 사례도 같은 준비 오류였고 실제 공급·materializer에는 미도달이다. 새 `26b4d892`의 Linux 전용 동적 fixture가 GNU `timeout`, `stat -c`, `sha256sum`을 쓰면서 macOS OS 조건을 두지 않았다. CI #503의 같은 `macos-26-arm64 20261123.0526.1`/Go1.27.4 platform은 240초에 성공했다. 제품·lock·CI runner 이미지 차이가 이 첫 실패를 설명하지 않는다. [결과 원장](../ci511-20261203/RESULT.md).

오답노트 `ci.md` L05(compile-time OS 구분), L06(정본 workflow 연결), INDEX의 첫 실패·범위 원칙과 기존 `scripts/check/responder_source_workflow_test.go`의 GNU stat/find Linux 동적 fixture 조건을 대조했다. 공급 스크립트를 macOS용으로 바꾸면 실제 호출자가 없는 OS에 새 계약을 넓히고, 테스트를 삭제하면 Linux 실패 주입 범위를 잃는다. 같은 동적 테스트에 기존 Linux OS 조건을 적용하고 정적 owner·workflow 변이 시험은 모든 OS에서 유지한다. 이는 기존 시험·지원 축소가 아니라 새 Linux 전용 fixture의 실행 조건 교정이다.

## 기준선 기능 대조

| 기능 | 마지막 성공 | 현재 후보의 실측·보존 경계 |
| --- | --- | --- |
| CI448 일반 126 부모·Linux 134.4분 | `358adf9`, 일반 PR PASS/skip0; 현재 Linux 8 leg 각120분 | 제품·시험 입력·timeout 변경0. #504 Quick·나머지 선행 job과 Linux 통합 8개 모두 PASS. 새 OS 조건은 Linux에서 실행 유지 |
| PyTorch CPU·cu126·cu130·cu132 ALLOW | CI448/CI449–451 및 S04 `e5c41bbc` 로컬 CPU 574.82초·cu126 2313.68초·cu130 2183.89초·cu132 1932.79초 PASS | `92345c4c..후보` 제품 `internal/`·lock diff0. 기존 실물 근거 재사용 범위만 확인, 이번 후보의 네 실물 재실행이라고 쓰지 않음 |
| Go gRPC 41모듈 4분 | CI448 및 S04 로컬 204.46초 PASS | 제품·입력·한도 diff0, 선행 실물 근거 재사용 범위만 확인 |
| 일반 Required·Bun/PNPM 소비자·macOS platform | #503 17/17, macOS 240초 | #504 Bun/PNPM 사전 공급 9/7초와 실제 소비자·Linux 통합 8개 PASS. macOS는 Linux fixture 준비 실패, Required는 그 결과만 집계해 FAIL. 교정 뒤 macOS 전체는 다음 hosted에서 확인 |

## 같은 유형 전수·로컬 회귀

- 새 `scripts/check/ci_runtime_supply_test.go`에서 OS의 GNU 명령을 직접 실행하는 테스트는 `TestCIRuntimeSupplyFailureRecoveryAndCache` 하나다. 나머지 두 테스트는 파일 문자열을 검사하므로 Darwin에서도 실행한다. #504 macOS 원본 로그의 다른 실패는 확인되지 않았고, 나머지 15개 job은 성공했다. Required는 macOS 실패의 후행 집계다.
- 교정 전: 정확한 #504 macOS 첫 실패. 교정 후 Linux `go test ./scripts/check -count=1` PASS(30.993초), Darwin arm64 교차 `go test -c` PASS. Darwin은 이 호스트에서 실행할 수 없으므로 hosted 결과가 최종 근거다. `git diff --check`, 정본 `scripts/check docs` PASS. 전용 교차 컴파일 자료 154,734,818 B 정리·부재 확인.
- 변경 범위는 테스트 파일 한 곳의 `runtime.GOOS` 조건뿐이다. 제품·workflow·공급 shell·기존 시험 입력/기대값/시간 한도는 변경하지 않는다. Linux 동적 테스트의 정상·거부·정리 주입은 그대로 실행된다.
- 로컬 코드 교정 commit/tree는 `61b98a55919b88f925fbab7e6dbd38fd1756fe83` / `ef5fa2483614f2f07b1d367817fcdfac1c240dbb`다. 원격 브랜치는 #504 종료까지 `9b17b199`에 그대로 두었다. 결과·PLAN 문서 커밋을 포함한 최종 push 후보를 아래 검사 후 확정한다.

## hosted 정보·시간 예산·실행 조건

- 다음 hosted에서만 얻는 정보는 macOS 26 arm64에서 새 Linux 전용 fixture가 실행되지 않고 정본 platform 전체가 성공하는지, 후보 PR의 Required가 실제 성공하는지다. #504 Linux 통합 8개 성공은 제품·공급 경로가 바뀌지 않은 범위에서 재사용한다.
- 직전 성공 완주 #503 macOS `240초 + 추가 표적 패키지 로컬 30.993초×1.3 = 280.3초 ≤ 1200초`; 해당 동적 사례는 macOS에서 이제 건너뛴다. #504 macOS는 준비 실패를 포함한 354초이며 완주 기준은 아니지만 보수 대조 `354 + 30.993×1.3 = 394.3초 ≤ 1200초`다. 코드 수정은 테스트의 OS 조건 네 줄뿐이므로 다른 job의 추가 실행 비용은 0초다. #504 Actions jobs API 실측 + 0초와 각 한도는 다음과 같다.

| Job | #504 초 + 추가×1.3 | 한도 초 |
| --- | ---: | ---: |
| Representative Wheel Corpus | 64 + 0 = 64 | 900 |
| Docs | 30 + 0 = 30 | 300 |
| Vulnerability | 126 + 0 = 126 | 900 |
| Security | 253 + 0 = 253 | 900 |
| gVisor Observer Helper | 297 + 0 = 297 | 1500 |
| Minimum Go | 160 + 0 = 160 | 600 |
| Quick | 394 + 0 = 394 | 900 |
| macOS | 위 #503 완주 기준 280.3; #504 보수 대조 394.3 | 1200 |
| Linux pipx | 1800 + 0 = 1800 | 7200 |
| Linux bun | 2253 + 0 = 2253 | 7200 |
| Linux exec-py | 2700 + 0 = 2700 | 7200 |
| Linux go-cargo-tf | 2614 + 0 = 2614 | 7200 |
| Linux pnpm | 1798 + 0 = 1798 | 7200 |
| Linux uv | 2026 + 0 = 2026 | 7200 |
| Linux npm-core | 2315 + 0 = 2315 | 7200 |
| Linux requirements | 2356 + 0 = 2356 | 7200 |
| Required | #503 성공 완주 20 + 0 = 20; #504 후행 실패 31 | 300 |

- #504 terminal 결과와 첫 실패·연쇄·당일 횟수·기준선·작업별 예산을 확인했다. 교정은 `61b98a55`/tree `ef5fa248`에 고정돼 있다. 계획·결과 문서와 함께 한 번 push한 뒤 진행 중 추가 push/rerun 없이 terminal까지 본다.
