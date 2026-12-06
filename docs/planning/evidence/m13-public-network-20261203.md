# 공개 Artifact HTTP 경계의 가용성 기준선과 교정 범위

2026-12-03. CI #502 Bun 공급 실패와 제품 네트워크 동작은 서로 다른 경계다. [원본 재검토](../../github-logs/ci509-20261202/NETWORK-RESILIENCE-REVIEW.md)와 [CI #505](https://github.com/rahoney/heliopause/actions/runs/47048912925)를 대조했다. 이 문서는 제품 변경 전 기준선 감사다. CI #502 당시의 DNS/IP/TCP·프록시 상태를 제품 원인으로 추정하지 않는다.

## 기준선 대조

| 기능 | 마지막 성공·실제 근거 | 현재 후보 `3a9b4c85` | 처음 달라진 커밋 | 설계 원문·보존 조건 |
| --- | --- | --- | --- | --- |
| PyTorch CPU·cu126·cu130·cu132 설치 ALLOW | CI448 `358adf9` 일반/CI449–451 CUDA; S04 `e5c41bbc` 로컬 네 프로필 PASS | 공개 PyPI 제품 경로는 #505에서 수정하지 않음. 이번 기준선 감사에서 네 프로필을 새로 실행하지 않음 | 없음: 현재 성공 경로의 회귀가 아니라 별도 장애 회복 공백 | [Journey-007](../../user-journey-cli-ia/04-results-retry-promotion.md#실행-중-일시적-실패와-자동-retry)의 동일 Artifact·검사 조건, 최초 실패 기록·완료 Run 불변 |
| Go grpc 41모듈 4분 이내 | CI448 `358adf9`; S04 로컬 204.46초 PASS | Go 공개 HTTP 클라이언트와 SumDB 소비자가 존재. #505 제품 경로 변경0 | 없음: 추가 장애 회복 요구 | Go/Cargo의 정확한 SHA·출처·검역과 기존 시험 한도 유지 |
| 일반 CI 126 부모·Linux 134.4분 | CI448 `358adf9` 일반 PR 성공; [CI #503](https://github.com/rahoney/heliopause/actions/runs/46902081701)·[CI #505](https://github.com/rahoney/heliopause/actions/runs/47048912925) 각각 17/17 | #505 정상 공급/소비자·macOS 보정 통과. 공개 HTTP 장애 주입은 포함하지 않음 | 없음: 이번 감사에서 제품·시험 한도 변경0 | 기존 8 Linux leg 각 120분·Quick/macOS/Required 한도 유지 |

## 기존 구현 판정

| 책임 | IMPLEMENTED | WIRED | QUALIFIED | ACCEPTANCE_CLOSED | 확인된 MISSING |
| --- | --- | --- | --- | --- | --- |
| GitHub Release, npm, PyPI, Go module, Cargo, Terraform 공개 GET | YES | YES | 정상 경로는 CI #505 포함 기존 근거; 연결 오류 주입은 NO | 네트워크 회복은 NO | 자체 `http.Transport` 6종의 독립 `DialContext` 상한, 실패 단계·시도 기록, 안전한 연결 실패 회복 |
| Bun npm 메타데이터 HTTP/2 헤더 복구 | YES | YES | CI #483와 로컬 지연 주입 | 이 좁은 분기만 YES | DNS/TCP 연결·다른 생태계·CI Bun 공급에는 적용되지 않음 |
| Inspection Run/Artifact 기록 | YES | YES | 기존 단일·배치 정상/거부 근거 | 현재 계약 범위에서만 YES | `Resolve`는 Run 생성 전, `Acquire`는 활성 Run 뒤. 재시도 때 최초 오류·attempt와 임시 자료 정리 보존 |

생산 생성자는 `internal/artifact/{githubrelease/client.go,npm/resolver.go,pypi/intake.go,gomodule/client.go,cargo/client.go,terraformprovider/resolver.go}`다. `gomodule.PublicHTTPClient`는 `internal/verification/gomodule/integrity.go`의 SumDB 소비자도 사용하고, Terraform 다운로드는 GitHub Release 클라이언트에도 위임한다. 현재 각 `http.Transport`에 `DialContext`가 없어 Go 1.27.4 `net/http/transport.go`의 시간 제한 없는 `zeroDialer`가 사용된다. 최상위 요청 기한은 있으나 단일 연결 대기가 이를 모두 쓸 수 있다. 일부 어댑터는 `Do`의 원인을 정적 오류로 바꾸며, `url.Error`를 그대로 노출하는 경로에는 서명 URL 유출 위험도 있다. 이는 코드상 가용성·진단 공백이고 #502 제품 장애 관측은 아니다.

## 교정 순서와 멈춤선

1. **경계 재현:** 동일 원본 소스와 시험에서 DNS 지연·TCP 연결 무응답, 연결 거부, TLS 실패, HTTP 오류, 본문 절단을 구분한다. 현재 요청 전체 기한과 오류 문자열, 임시 파일·Run 상태를 기록한다. 공개망 재실행으로 희귀 오류를 기다리지 않는다.
2. **최소 공통 교정:** 생산 HTTP 연결에 요청 전체 기한보다 짧은 상한을 두고, 이미 있는 정확한 GET만 응답 전 연결 실패에서 한 번 더 시도한다. 두 시도는 기존 총 기한을 공유한다. HTTP 상태·TLS 검증·본문 무결성 실패는 네트워크 재시도로 승격하지 않는다. 첫 시도와 최종 오류의 단계·유형을 비밀 없는 형태로 보존한다. 테스트 주입 클라이언트와 기존 redirect·proxy·크기·SHA·서명 의미는 유지한다.
3. **전체 소비자 검증:** 고정 npm/PyPI/Go/Cargo/Terraform/GitHub 정상과 위 음성 사례, Go SumDB, Bun HTTP/2 기존 복구, 검사 완료·무승격·정리, canonical Quick/security/docs를 확인한다. PyTorch CPU·세 CUDA와 gRPC 41모듈의 동일 입력·한도는 변경 영향에 따라 독립 재실행한다. hosted CI가 필요하면 별도 `ci_discipline.md` PLAN과 작업별 예산을 먼저 채운다.

한 번도 검증해 보관하지 않은 새 Artifact를 모든 외부 경로가 끊긴 상태에서 얻을 수는 없다. 보장 대상은 짧은 연결 장애의 제한된 회복, 지속 장애의 유한한 실패와 정확한 이유, 완전한 검증 이전 반입 금지다. 기존 성공을 지원 축소로 대체하거나 Run 이력을 덮어쓰지 않는다.

## 제품 경계 재현과 현재 교정

- 고정 Go 1.27.4의 실제 `net/http`로 로컬 서버에 접속할 때 `http.Client.Timeout`의 deadline은 `Transport.DialContext`로 전달되지 않고 request context value는 전달됨을 확인했다. 따라서 총 요청 기한만으로 연결 1회에 별도 복구 여유가 생기지 않는다. 이 증거는 제품의 설계 공백이며 #502의 과거 DNS/IP/TCP 물리 원인을 특정하지 않는다.
- npm `Resolve`의 정확한 GET에 첫 `dial tcp: context deadline exceeded`를 주입했다. 교정 전 `TestResolveRecoversOneConnectTimeoutBeforeMetadata`는 원본 호출 1회와 오류로 RED였다. 공통 `publichttp.Do` 및 생산 `DialContext` 연결 후 같은 시험은 두 번째 원본 응답으로 GREEN이다.
- 공통 경계는 연결당 최대 15초 및 현재 남은 요청 기한의 3/5를 사용하고, 첫 연결 실패의 DNS 임시/timeout 또는 TCP dial에 한해 정확한 body 없는 GET을 한 번 재시도한다. 두 번째 연결의 상한은 남은 총 기한에서 다시 산정한다. 두 시도는 원래 요청 기한과 `Client.Timeout`을 공유한다. TLS 인증서·HTTP status·본문/무결성 실패는 재시도하지 않는다. terminal 오류에는 URL·주소·query를 제외한 첫/마지막 실패 종류를 담고 context 취소·deadline 원인만 안전하게 보존한다.
- 여섯 공개 Artifact adapter와 Go SumDB 소비자의 직접 GET를 대조해 연결했다. 기존 Bun HTTP/2 헤더 retry, redirect/proxy/요청·본문 한도/검증 계약은 유지한다. 실제 로컬 HTTP 서버의 첫 dial 실패 주입에서 dial 2회, 서버 수신 GET 1회로 복구했다. 일시적 DNS와 영구 DNS 분기, TLS/HTTP/본문 음성도 검사했다.
- 첫 전체 adapter 검사에서 SumDB의 기존 deadline 진단이 timeout으로 바뀌어 FAIL했다. 원인은 안전한 오류 포장이 `context.DeadlineExceeded` sentinel을 버린 것; context sentinel만 다시 보존한 뒤 SumDB와 전체 여덟 관련 package 검사가 PASS다. 이어 영구 DNS 오류를 주입하자 기존 `dns` 진단이 `transport`로 바뀌어 RED였다. URL·주소를 담지 않는 공통 오류의 마지막 유형만 SumDB에서 읽어 GREEN으로 복원했다. 첫 Quick은 공통 패키지의 architecture allowlist 누락으로 FAIL했다. 사용처 일곱 곳만 명시하고 Core/상위 계층 거부 시험을 더한 뒤 foundation PASS다.
- 고정 Go 1.27.4와 전역 품질 도구의 compiler metadata 불일치로 첫 Quick/security가 제품 검사 전 `unavailable`이었다. 전역 도구를 바꾸지 않고 임시 전용 캐시에 canonical bootstrap을 마쳤다. `1a3fe713` 소스에서 `go run ./scripts/check quick`, `security`, `docs` 및 `git diff --check`가 모두 PASS다. 기존 여덟 관련 package와 공통 HTTP의 정상·거부 시험도 PASS다.

## 동일 후보 실물 기준선과 최종 진단 교정

- 분리된 Ubuntu 24.04 검증 컨테이너에 고정 Go 1.27.4, Docker 29.9.2, 잠긴 gVisor 여섯 파일과 잠긴 시험 이미지를 준비했다. Go gRPC 41모듈의 실제 get/download는 2 CPU에서 185.10초로 4분 이내 PASS했고, Go pflag 직접 다운로드도 29.33초 PASS했다. 시험 입력·기대값·시간 한도는 그대로다.
- `1a3fe713` 제품 바이너리로 PyTorch CPU 595.38초(15분), cu126 2372.39초, cu130 2047.80초, cu132 2145.01초(각 40분)에 실제 설치·ALLOW까지 PASS했다. CPU 10개 및 CUDA 각 29개 staging manifest와 완료된 동적 검사 결과를 확인했고, CUDA 각 29개 휠의 이름·버전·파일명·SHA-256은 S04 보존 기준선과 정확히 같았다. cu126은 검증 컨테이너의 외부 CPU 할당을 실행 중 2개에서 4개로 변경한 혼합 환경이고, cu130/cu132는 처음부터 4개였다. 각 프로필에서 helper 종료 0, 원래 개발 클라이언트 복원, 내부 컨테이너·볼륨 0을 확인했다.
- CPU 첫 실행은 고정 Node 응답기 이미지의 검증 컨테이너 준비 누락으로 동적 검사 10건이 `INCOMPLETE`였다. 같은 휠과 검사 계획에서 출력 전용 계측으로 `fixed guest responder supply is unavailable or changed`를 확인했다. 잠긴 Node 이미지를 준비한 뒤 원래 제품 시험을 재실행해 위 CPU PASS를 얻었다. 제품·시험·한도 변경은 없었다.
- 완료된 CPU·CUDA 네 프로필의 프로세스 FD/cwd/exe/root·mount와 내부 Docker 참조가 0임을 확인했다. 작은 증거·journal·manifest archive와 해시를 남긴 뒤 정확한 해당 evidence/cache 디렉터리만 삭제했다. CUDA 세 프로필에서 회수한 할당량은 각각 10,253,803,520 / 8,586,932,224 / 8,480,587,776바이트다. 절차·원본 로그·정리 영수증은 `/tmp/haa-product-qualification-20261203/PLAN.md`와 같은 디렉터리에 있다.
- 실물 시험이 진행되는 동안 GitHub Release 메타데이터와 서명 자산 요청의 바깥 오류 경계가 공통 HTTP의 비밀 없는 시도·실패 분류를 버리는 것을 별도로 재현했다. 교정 전 두 dial이 정적 오류로만 보였고, 서명 자산은 redirect 뒤 두 dial이어도 정적 오류로만 보였다. `safeReleaseRequestError`로 공통의 안전한 `RequestError`만 보존했고, 원 URL·서명 query·peer 문자열을 드러내지 않는 회귀를 추가했다. 교정 전 RED, 출력 전용 교정 overlay GREEN, 최종 소스의 GitHub Release 전체 패키지 PASS 및 Terraform 패키지 PASS다. 최종 소스에서 전용 Go 1.27.4 도구를 사용한 canonical Quick·security·docs도 PASS다. 이 마지막 소스 교정은 PyTorch/Go 시험 바이너리를 만든 뒤 적용됐으며 그 소비자 코드는 바뀌지 않았다. 최종 소스의 hosted CI 결과는 별도로 기록한다.
- CI #502 당시의 DNS/IP/TCP·프록시 물리 상태는 여전히 확인되지 않았다. 이 제품 교정은 짧은 공개 GET 연결 실패의 유한한 회복과 지속 실패의 안전한 진단을 검증한 것이며, 과거 CI 공급 실패의 원인 확정이나 모든 외부 장애의 제거로 기록하지 않는다.
