# M13 공개 Artifact GET 복구 후보의 최초 hosted CI 계획

- 상태: 로컬 기준선·최종 품질 검사와 push 전 점검 PASS. 최초 hosted 실행 준비 완료.
- 실행 구분: 정상 진행. 대상은 `milestone/m13-004-public-network`의 새로운 제품 변경 첫 검증이다. 실패 재시도가 아니며, KST 2026-12-03의 #504 실패 재시도와 #505 성공 후의 별도 계획이다.
- 선행 묶음: S04 `e5c41bbc`의 PyTorch 네 프로필과 Go gRPC 41모듈 로컬 PASS, [CI #505](https://github.com/rahoney/heliopause/actions/runs/47048912925) `47048912925`/attempt 1의 일반 PR 17/17 PASS. #502 Bun 공급의 당시 물리 DNS/IP/TCP·프록시 원인은 미확정이며 이번 제품 변경의 원인으로 귀속하지 않는다.
- 브랜치: `milestone/m13-004-public-network`, 기준 `3a9b4c85`; PR base `milestone/m13-s04-release-scanner`. 제품·증거 commit `b79df4b54a294dfa227de365e14659119f5c2c09`, tree `ebbbcc38401f160070dff5e04f2504d3326af5d3`. 이 PLAN만 추가하는 최종 commit/tree와 hosted run ID/attempt는 push·PR 직후 결과 원장에 기록한다.

## 기준선 기능 대조

| 보존 기능 | 마지막 성공 | 이번 후보의 로컬 실제 결과 |
| --- | --- | --- |
| PyTorch CPU 설치 ALLOW | CI448 `358adf9` 일반, S04 `e5c41bbc` 574.82초 | 같은 잠긴 입력·시험·15분 한도에서 실제 설치/ALLOW 595.38초 PASS, 완료된 동적 검사 10건, manifest 10건. 첫 검증 컨테이너 준비 누락(Node 고정 이미지)을 계측해 교정한 후 원제품 재실행 결과 |
| PyTorch cu126 설치 ALLOW | CI449 CUDA 전용, S04 2313.68초 | 실제 설치/ALLOW 2372.39초 PASS, manifest 29건·S04 SHA 전부 일치. 외부 검증 컨테이너 CPU 2→4개 혼합 실행, 내부 시험·한도 불변 |
| PyTorch cu130 설치 ALLOW | CI450 CUDA 전용, S04 2183.89초 | 실제 설치/ALLOW 2047.80초 PASS, 29개 SHA 일치, 처음부터 외부 4 CPU |
| PyTorch cu132 설치 ALLOW | CI451 CUDA 전용, S04 1932.79초 | 실제 설치/ALLOW 2145.01초 PASS, 29개 SHA 일치, 처음부터 외부 4 CPU |
| Go grpc 41모듈 get/download 4분 이내 | CI448, S04 204.46초 | 같은 실제 `grpc@v1.76.0` 41모듈, 2 CPU 185.10초 PASS; 12 CPU도 206.26초 PASS. pflag 직접 29.33초 PASS |
| CI448 일반 시험 126부모·Linux 134.4분 | CI448 일반 PR, 이후 승인된 Linux 8 leg 각 120분; #505 일반 PR 17/17 | 제품 경계의 기존 정상·음성 패키지와 위 실물 시험 PASS. 시험 입력·기대값·시간 한도·workflow diff 0. 전체 일반 17 job과 macOS는 이번 hosted에서 최종 확인 예정 |

실물 시험 바이너리는 GH 진단 wrapper 교정 전 `1a3fe713`에서 빌드했다. 후속 최종 소스 수정은 `internal/artifact/githubrelease/client.go`의 두 오류 반환과 동일 패키지 회귀 테스트에만 국한된다. PyTorch/Go의 변경된 공통 HTTP 코드와 실물 입력은 그대로이며 최종 전체 hosted 결과를 별도로 요구한다. 검증 컨테이너의 원본 로그·프로세스 참조 검사·작은 증거 archive·정리 영수증은 `/tmp/haa-product-qualification-20261203/PLAN.md`에 있다.

## 로컬 원인·같은 유형 전수·오답노트

- 기존 생산 `http.Transport` 여섯 곳의 `DialContext` 부재, 전체 기한에 종속된 연결 1회, 정적 오류가 연결 실패 정보를 버리는 경로를 재현했다. Go 1.27.4에서 `http.Client.Timeout` deadline이 `DialContext`로 직접 전달되지 않는 것을 확인했다. 정확한 body 없는 공개 GET의 첫 DNS 일시/timeout·TCP dial 실패만 원래 총 기한 안에서 한 번 복구하고, 연결당 최대 15초/남은 기한 3/5를 적용했다. TLS/HTTP/본문·무결성 실패는 재시도하지 않는다. URL·주소·서명 query를 제외한 첫/마지막 실패 종류만 남긴다.
- 여섯 adapter의 직접 GET, Go SumDB, Terraform→GitHub Release 위임을 전수 대조했다. 첫 공통 오류 포장에서 SumDB deadline sentinel이 사라진 회귀와 DNS 분류 회귀를 로컬 RED/GREEN으로 교정했다. GitHub Release 두 외부 반환의 안전 진단 누락도 overlay RED/GREEN 뒤 최종 소스 회귀로 확인했다. npm 첫 dial 실패 복구, 영구 DNS, TLS/HTTP/본문 거부, Bun HTTP/2 기존 분기를 관련 패키지에서 통과했다.
- `docs/lessons/INDEX.md`의 green 기능 보존, `regression_baseline.md` §4의 네 PyTorch/Go/일반 CI 기준선, `ci_discipline.md` §3의 첫 오류·계산, `sandbox.md`의 소켓 권한·고정 DNS 기록을 대조했다. 로컬 `httptest`의 `EPERM`은 그 샌드박스의 소켓 권한으로, 같은 바이너리를 검증 컨테이너에서 통과시켰다. 전역 `actionlint` Go compiler identity 불일치는 전용 Go 1.27.4 cache bootstrap으로 교정하며 제품/시험 계약을 바꾸지 않는다.
- 최종 로컬 명령/결과: `go test` GitHub Release 전체는 검증 컨테이너에서 PASS(7.286초), Terraform 패키지는 호스트에서 PASS(0.797초). 전용 Go 1.27.4 품질 도구로 `go run ./scripts/check quick`, `security`, `docs` 모두 PASS. 최종 `git diff --check`와 commit/tree는 push 전에 기록한다. 첫 Quick은 오래된 전역 `actionlint` identity에서 제품 검사 전 `unavailable`이었고 전용 bootstrap으로 해결했다.

## hosted에서만 확인할 정보와 시간 예산

최종 commit의 병렬 일반 PR 17 job, macOS, 잠긴 hosted 공급·runner 환경에서 새 공통 공개 HTTP 경계와 기존 소비자가 함께 통과하는지 확인한다. #502의 과거 물리 상태를 재현하는 실행은 아니다. CI 중 중복 push/rerun 없이 terminal 결과와 첫 실패를 읽는다.

예산은 #505 Actions jobs API의 완주 실측에 최종 표적 패키지 로컬 최대 7.29초 ×1.3을 올림한 10초를 영향 가능 job마다 보수적으로 더했다. 새 패키지 시험의 실제 추가 실행 비용은 이보다 작다. Docs/Required는 제품 시험을 직접 실행하지 않으므로 +0이다. 기존 한도는 변경하지 않는다.

| Job | #505 완주 초 + 보수 추가 초 = 후보 초 | 한도 초 |
| --- | ---: | ---: |
| Docs | 28 + 0 = 28 | 300 |
| gVisor Observer Helper | 367 + 10 = 377 | 1200 |
| macOS | 257 + 10 = 267 | 1500 |
| gVisor Linux Integration (exec-py) | 3345 + 10 = 3355 | 7200 |
| Vulnerability | 156 + 10 = 166 | 900 |
| Representative Wheel Corpus | 72 + 10 = 82 | 900 |
| Minimum Go | 232 + 10 = 242 | 600 |
| Security | 240 + 10 = 250 | 900 |
| gVisor Linux Integration (go-cargo-tf) | 1867 + 10 = 1877 | 7200 |
| gVisor Linux Integration (uv) | 2039 + 10 = 2049 | 7200 |
| gVisor Linux Integration (pnpm) | 2390 + 10 = 2400 | 7200 |
| Quick | 479 + 10 = 489 | 900 |
| gVisor Linux Integration (bun) | 2403 + 10 = 2413 | 7200 |
| gVisor Linux Integration (requirements) | 2318 + 10 = 2328 | 7200 |
| gVisor Linux Integration (pipx) | 1781 + 10 = 1791 | 7200 |
| gVisor Linux Integration (npm-core) | 2516 + 10 = 2526 | 7200 |
| Required | 30 + 0 = 30 | 300 |

## 시작 조건

- 최종 Quick/security/docs와 `git diff --check`, 변경 경로 전수 대조 PASS. 입력·시험·한도·workflow 차이 0이다.
- `b79df4b5` 제품 commit과 이 PLAN만 추가한 최종 push head를 고정하고 PR에서 최초 hosted 실행 ID/attempt를 결과 원장에 기록한다. 결과는 terminal 17 job까지 확인한다.
