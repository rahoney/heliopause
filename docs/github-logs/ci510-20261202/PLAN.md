# S04 PR #44: Bun 공급 연결 계측과 pipx 중단 복구 교정 검증

- 실행 구분: 실패 재시도
- 오늘 재시도: 0
- 2026-12-02 KST 현재 이 실패 검증의 재시도 실행 ID·attempt 없음. 대상은 `e5c41bbc`의 일반 PR [CI #502, 46833599202 attempt 1](https://github.com/rahoney/heliopause/actions/runs/46833599202)이다. 직전 일반 `main` [CI #501](https://github.com/rahoney/heliopause/actions/runs/46643368474)은 17/17 성공했다. #502는 15/17 작업 성공, Bun·pipx 실패로 Required가 실패했다. 사용자가 2026-12-02에 원인 파악을 위한 계측과 실행을 명시적으로 승인했다.

## 첫 오류, 인과와 범위

- Bun 첫 오류는 07:48:59 UTC의 `curl: (28) Failed to connect to github.com port 443 after 15003 ms: Timeout was reached`다. 고정 Bun 1.4.4 archive의 첫 HTTPS 연결이 기존 `--connect-timeout 15` 안에 성립하지 않았고 HTTP/바이트 검증·Bun 시험은 미도달했다. 같은 러너는 07:33:29 UTC checkout을 성공했다. #501·#502의 runner 2.338.2, Ubuntu image 20261122.23.1, AWS us-west-2 및 Bun 공급 스크립트·lock·workflow는 같다. 연결 순간의 DNS/IP 선택·TCP·프록시·TLS 하위 원인은 원본 로그에 없어 미확정이다. 이번 변경은 그 구간을 계측한다. 재발하지 않으면 과거 실패의 물리적 원인을 확정하지 않는다.
- pipx 첫 오류는 사설 `/usr/lib` overmount 뒤 `releaseinstall` 시험 바이너리의 ELF interpreter `/lib64/ld-linux-x86-64.so.2`를 찾지 못한 것이다. 제품 중단 복구와 후속 pipx 시험은 미도달했다. CI의 해당 시험 바이너리 한 개만 `CGO_ENABLED=0`으로 컴파일하며 시험 입력·기대·한도는 보존한다. 로컬에서 원래 동적 ELF의 실패 경계와 정적 ELF의 PT_INTERP 부재, 기존 namespace 24사례 PASS를 확인했다.
- CI 규율 §3–4, 회귀 기준선 §4 및 오답노트 `ci.md`의 CI440 연결 원인 미확정, CI482 HTTP/2 헤더 timeout, CI479 첫 실패 사례를 대조했다. CI482는 레지스트리 메타데이터 응답이고 이번은 GitHub archive 첫 연결이다. 같은 `--connect-timeout 15` 소비자는 PNPM CI 및 release build의 Bun/PNPM이지만 이번 직접 실패는 `scripts/ci-bun-runtime.sh` 한 경로다. 그 소비자·제한은 바꾸지 않는다.
- 대안은 실패한 코드 변경을 되돌리거나 좁히는 것, 그리고 연결 재시도/시간 상향이다. Bun 공급 관련 코드 diff가 #501에서 #502 사이에 없어 되돌릴 원인 변경은 확인되지 않았다. 재시도/상향은 하위 원인·필요성 미확정으로 적용하지 않는다. 이번 후보는 진단만 추가한다. CI 규율의 무교정 반복 금지와 충돌하는 지점은 사용자의 명시적인 원인 규명·계측 승인에 따라 이 한 진단 실행으로 한정한다.

## 로컬 검증과 이번 CI의 정보

- 원래 Bun 스크립트에 `curl` exit 28을 주입해 상위 전달과 준비 전 정리를 확인했다. 변경 뒤 같은 실패 경계에 `curl` exit 28, DNS 결과·접속 IP·단계 시간, 가짜 서명 리다이렉트 URL을 주입했다. 원래 exit 28이 유지되고 URL 토큰은 로그에 없었다. 정상 주입에서는 exit 0, 시간 출력과 상세 임시 로그 삭제를 확인했다. `bash -n scripts/ci-bun-runtime.sh`, `go test ./scripts/check -count=1`(17.301초), `git diff --check` PASS. 실제 고정 URL은 별도 로컬에서 HTTP 200, 51,794,595 B, 고정 SHA-256으로 확인했으나 다른 네트워크의 결과다.
- 이번 CI에서만 얻을 정보는 **실패했던 hosted Bun 러너의 새 연결 시도에서 선택된 주소, DNS/TCP/TLS 시간, 프록시 존재, HTTP 상태와 실제 Bun/pipx 후행 시험 결과**다. 성공하면 현재 연결 가용성만 판정하고 과거 timeout의 물리적 원인은 미확정으로 유지한다.
- 원본 #502의 Quick 등 15개 성공 결과는 같은 제품 소스·시험 입력의 근거로 재사용한다. 정본 Quick은 이 로컬 환경의 고정 actionlint tool owner 불일치로 미완료이며 이번 CI에서 확인한다.

## 기준선 기능 대조

| 기능 | 마지막 성공과 이번 후보의 실제 근거 |
| --- | --- |
| PyTorch CPU 정상 ALLOW·설치 | 일반 CI448 `358adf9` 및 #502 exec-py 성공. 이번 S04 후보의 동일 제품 코드로 로컬 574.82초, wheel 10개·설치 15,218파일·원장 10/10 완료. |
| PyTorch cu126 | CI449 전용 성공. 이번 제품 후보 로컬 2,313.68초, wheel 29개·설치 16,113파일·원장 30/30 완료. |
| PyTorch cu130 | CI450 전용 성공. 이번 제품 후보 로컬 2,183.89초, wheel 29개·설치 16,116파일·원장 30/30 완료. |
| PyTorch cu132 | CI451 전용 성공. 이번 제품 후보 로컬 1,932.79초, wheel 29개·설치 16,116파일·원장 30/30 완료. |
| Go gRPC 41모듈 get·download 4분 | CI448 및 #502 go-cargo-tf 성공. 이번 제품 후보 로컬 204.46초 PASS. |
| CI448 일반 126개·Linux 134.4분 | CI448 일반 `pull_request`, CUDA 전용 비활성. #502 일반은 15/17 작업 성공, Bun 공급과 pipx 시험 준비에서 실패. 본 후보는 제품·시험·입력·job 한도·matrix를 변경하지 않는다. 전체 일반 17/17은 이번 재실행에서 판정한다. |

## 시간 예산

#501 완주 실측 + 신규 계측·컴파일 로컬 최대 10초 × 1.3으로 계산한다. 기존 한도는 유지한다. Bun은 2503+13=2516<7200초, pipx는 1782+13=1795<7200초다. 그 외에는 추가 시험·작업 0개이며 #502 성공 작업의 실측을 사용한다.

| 작업 | 실측 또는 예상 초 | 한도 초 |
| --- | ---: | ---: |
| Quick / Docs / Minimum Go | 336 / 30 / 234 | 900 / 300 / 600 |
| Security / Vulnerability / macOS | 168 / 132 / 338 | 900 / 900 / 1500 |
| Observer Helper / Wheel Corpus | 343 / 78 | 1200 / 900 |
| Linux bun / pipx | 2516 / 1795 | 7200 / 7200 |
| Linux pnpm / npm-core / go-cargo-tf | 2830 / 1730 / 1829 | 7200 / 7200 / 7200 |
| Linux requirements / uv / exec-py | 2991 / 2021 / 3261 | 7200 / 7200 / 7200 |
| Required | 34 | 300 |

## 실행 원장

실행 전. PR #44의 동일 브랜치에 이 계획과 검증된 교정·계측만 푸시한다. 시작 후 run ID·attempt·KST 시각을 기록하고 20분 읽기 전용 조회로 종료까지 확인한다.
