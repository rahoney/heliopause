# CI #504 첫 실패와 교정 범위

- 실행: [Heliopause CI #504](https://github.com/rahoney/heliopause/actions/runs/47042571963), `47042571963` attempt 1, PR #44 head `9b17b199b07d74d71a25efa370b4d4806eb7fae0`, checkout merge `c6224d84768ccbabe8cad02c76ebae3ed8efdb42`.
- 상태: 종료. 전체 17개 중 15개 성공, macOS 실패, macOS 결과를 집계한 Required 실패. Linux 통합 8개는 모두 성공했다. 후속 push/rerun 없음.

## 첫 실패

[macOS job `144034324691`](https://github.com/rahoney/heliopause/actions/runs/47042571963/job/144034324691)의 `Run canonical platform profile offline`에서 2026-12-03 05:32:01 UTC `scripts/check/ci_runtime_supply_test.go:21`의 Bun 연결 회복 주입 사례가 `exec: "timeout": executable file not found in $PATH`로 실패했다. 같은 테스트의 PNPM·지속 실패·HTTP·해시·시간 종료 사례도 동일하게 준비 단계에서 실패했고, 제품 HTTP/실제 Bun 공급에는 도달하지 않았다. Go `1.27.4 darwin/arm64`, runner image `macos-26-arm64 20261123.0526.1`이었다.

직전 [CI #503 macOS job `143534138979`](https://github.com/rahoney/heliopause/actions/runs/46902081701/job/143534138979)은 같은 macOS 이미지·Go 버전·platform 명령에서 성공(240초)했다. 이번 첫 차이는 `26b4d892`가 추가한 Linux 전용 셸 공급 주입 테스트다. 대상 스크립트는 GNU `timeout`, `stat -c`, `sha256sum`을 쓰지만 테스트의 OS 조건이 빠져 있었다. 런타임 공급 스크립트는 Ubuntu CI와 태그 빌드에서만 실행된다. #504의 Bun·PNPM 사전 공급 단계는 두 Linux 작업에서 모두 성공했다. Actions API 실측에는 lock 확인을 포함한 사전 공급 step이 Bun 9초·PNPM 7초다. #502의 과거 연결 실패 물리 원인과 이 macOS 테스트 준비 실패는 별개다.

## 로컬 교정·검증

저장소의 기존 `TestResponderSourceShellPreservesForeignStateAndRejectsUnknownQueries`와 같이 동적 Linux 셸 주입 테스트의 시작에서 `runtime.GOOS != "linux"`를 검사하고 macOS에서는 사유를 남겨 건너뛴다. 같은 파일의 정적 공급 owner·workflow 변이 시험은 macOS에서도 계속 실행된다. 기존 제품 시험·입력·timeout·Linux 동적 사례는 변경하지 않는다.

- 교정 전: #504 macOS 원본 위와 같이 FAIL. `scripts/check/ci_runtime_supply_test.go`의 신규 테스트가 OS 조건 없이 `exec.Command("timeout", ...)`을 호출했다.
- 교정 후: Linux `go test ./scripts/check -count=1` PASS(30.993초), `GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ... go test -c ./scripts/check` PASS. Darwin 교차 컴파일은 실행 결과가 아니며 실제 macOS 재검증은 후속 hosted 후보에서만 얻는다.
- 전용 Darwin 교차 빌드 캐시·시험 바이너리 154,734,818 B는 신원·결과 기록 뒤 제거하고 경로 부재를 확인했다.

## 남은 판정

#504 [PNPM job `144034325363`](https://github.com/rahoney/heliopause/actions/runs/47042571963/job/144034325363)은 성공했다. 원본 로그 245–246행의 고정 archive 최초 공급 HTTP 200·SHA 검증 1회 뒤 3303·3432·4035행에서 같은 작업 캐시가 재검증되어 쓰였다. 실제 단일·peer frozen lockfile 시험(3479·3482행)과 helper 종료·복원(3551·3665·4065·4105행)은 모두 PASS다. Pipx Linux job도 성공했다. 성공을 연결 재시도 분기 실행으로 해석하지 않는다.

#504 [Bun job `144034325261`](https://github.com/rahoney/heliopause/actions/runs/47042571963/job/144034325261)도 성공했다. 원본 로그 245–246행에서 고정 ZIP HTTP 200·SHA 검증 시도 1, 3262·3361행에서 캐시 적중 2회, 3263·3362행에서 기존 native materializer의 Bun 1.4.4/SHA/NOTICE 일치를 확인했다. 실제 project transitive·peer(3319·3321행), Bun CLI 단일·peer(3406·3409행), native original 업데이트(3432행), helper 종료·복원(3560·3674·4048·4088행)도 PASS다. 이 실행은 연결 실패 분기를 밟지 않았으므로 #502의 물리적 장애 해결이라고 주장하지 않는다.

#504의 나머지 작업은 Security·Observer·Quick·Minimum Go·Corpus·Docs·Vulnerability와 Linux 통합 8개 전부 성공했다. [Required job `144052913827`](https://github.com/rahoney/heliopause/actions/runs/47042571963/job/144052913827)은 `MACOS_RESULT: failure`를 받은 집계 단계에서 실패했다. 독립된 제품 실패나 Linux 실패는 확인되지 않았다. Actions jobs API의 시작·종료 시각 차이는 macOS 354초, Required 31초다. 다음 재시도 범위와 작업별 예산은 [PLAN](../ci512-20261203/PLAN.md)에 둔다.
