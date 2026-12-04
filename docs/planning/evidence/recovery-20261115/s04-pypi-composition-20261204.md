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
