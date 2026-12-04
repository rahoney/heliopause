# S04 PyPI 내용 검사 연결 — 2026-12-04

기준선은 PR #44 head `3a9b4c8572a01ca46c50970493dd8a6fe36727c9`다. 기존 `internal/inspection/pypi/source_content.go`의 필수 Python 내용 검사와 보호된 source scanner 실행기는 구현돼 있었으나 생산 `WithSourceContent` 호출자는 0개였다. 이번 변경은 그 누락만 다룬다.

| 범위 | 이전 | 이 후보 |
| --- | --- | --- |
| PyPI 기본 pip/UV, UV project, UV run, pipx run | `NewStaticInspector`만 구성 | 공통 `newPyPIStaticInspector`를 통해 설치된 release의 보호 scanner 공급 신원·관찰기에 연결 |
| scanner 없는 기존 release | 기존 정적 검사 | 같은 기존 정적 검사 |
| scanner 공급 신원 또는 보호 실행기 실패 | 구성 전에 실패 | 실패를 반환하며 기본 정적 검사로 대체하지 않음 |

공급 연결의 `RuntimeLease.Installed`·`SourceScannerImage`·archive SHA-256·`NewProtectedSourceScanner`는 기존 npm 생산 경로와 공유한다. 모든 PyPI 정적 검사기는 기존 `StaticInspector.WithSourceContent`에만 결합하며 원본 wheel/sdist inventory, dynamic 검사, Policy, 시험 입력·한도는 수정하지 않았다. `uvProjectExecutor`는 생산 함수 인자에서만 쓰이던 타입이므로 제거하고 실제 설치 실행기 타입을 전달한다.

## 확인한 범위

- Linux 정본 `scripts/check quick` exit 0. 첫 샌드박스 실행은 로컬 socket 생성 거부로 기본 시험 실패했고, 같은 소스·시험·한도로 소켓 사용이 가능한 실행에서 통과했다. 작업 전용 캐시의 품질 도구는 저장소 `scripts/check bootstrap`으로 Go 1.27.4 잠금에 맞췄다.
- `.claude/tools/rebuild-step-check.sh 3a9b4c85 --full` exit 0. 선언 증감은 미사용 타입 1개 제거와 Linux/비Linux의 PyPI helper 2개 및 공유 scanner helper 1개 추가다. 참조 없는 공개 선언·끊긴 workflow 시험 이름은 0개였다.
- PyPI source-content 및 Bootstrap의 Python/UV/pipx 표적 시험 통과. Darwin arm64의 Bootstrap 시험 빌드 통과. `git diff --check` 통과.

이 결과는 **WIRED 후보 / QUALIFIED=NO / ACCEPTANCE_CLOSED=NO**다. 서명된 v3 공급물로 실제 pip/UV/UV project/UV run/pipx run에서 정상·의심·불완전 보고 및 승격 거부를 재현하지 않았다. CI #506의 PyTorch CPU·cu126·cu130·cu132 성공은 이 연결 전 제품 tree의 결과다. 보존 CPU 설치 inventory의 `.py` 4,973개/89,628,591 bytes는 전체 graph 계측이며 scanner 작업별 실제 소요·파싱·보고 완결성의 증거가 아니다. D1의 최종 필수 검사 적용·profile/Policy 결정과 전체 S04 수용은 계속 열려 있다. PR 병합·새 hosted CI·서명 배포는 실행하지 않았다.

## rc.10 공급 호환성

| 경계 | 성공 기준선 | `c0f70c93`에서 드러난 차이 | 교정 |
| --- | --- | --- | --- |
| 기존 PyPI 및 PyTorch | CI #506의 기존 경로에서 CPU·cu126·cu130·cu132 통과 | 새 bootstrap이 rc.10의 npm 전용 검사기에도 Python 프로필을 요구 | SHA-256이 기존 npm 전용 archive와 같을 때 기존 PyPI 검사 계획을 사용 |
| rc.10 npm | `1a60c521` 공식 릴리스의 실제 설치·갱신과 이미지 부재 시 반입 거부 | 같은 scanner 생성 함수를 공유 | 기존 npm 공급 선택을 유지하고 선택된 공급은 보호 실행기 생성 실패를 그대로 반환 |
| 새 통합 공급 | `25417518` 로컬 worker 및 `8d7bc9dc` 릴리스별 신원 검증 | 설치된 통합 공급으로 Python을 호출할 종단 근거가 필요 | 통합 공급의 보호 실행을 필수로 유지하고 실패를 기존 정적 검사로 대체하지 않음 |

보존 archive SHA-256 `54199f9f9f7a76e00260c4b1ae11de875c2c3385c57b9db20a5c4b051b349745`를 확인했다. 추출한 worker SHA-256은 `37727996ac023401de51f00a4ca1dc73523ae48eb0477a13e707e38d8d0aabd4`다. 같은 v3 프레임으로 정상 JS `const sample = 1;`와 Python `sample = 1`을 전달했다. 각각 상태 0과 3을 반환했으며 두 보고서 모두 npm 프로필이었다. 실행 후 임시 worker 경로의 부재를 확인했다. 4,994,096 논리 바이트와 4,997,120 할당 바이트를 회수했다.

호환 분기를 제거한 임시 overlay에서 새 표적 시험이 실패했다. 교정본에서 구형 공급의 Python 제외, 구형 npm 및 릴리스별 Python의 보호 실행기 필수 경계를 통과했다. Bootstrap·npm·PyPI·releaseinstall·sandbox의 관련 기존 시험도 통과했다. 구형 공급에 새 검사 적용을 좁히는 교정이며 신규 D1 정책 수용은 별도다.
