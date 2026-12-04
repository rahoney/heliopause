# S04 Rust 검사기 로컬 검증

부모 `befbaede`의 통합 검사기는 Rust 태그를 지원하지 않았다. 11-28 비교 시험과 같은 `tree-sitter-rust 0.24.2`를 `ast-grep-language 0.51.3`에 연결했다. 원본 crate의 SHA-256은 `439e577dbe07423ec2582ac62c7531120dbfccfa6e5f92406f93dd271a120e45`이며 MIT 선언과 동봉 LICENSE를 확인했다. 기존 `helox.source-scan/v3`에 프로필 `rust-source-rules-v1/ast-grep-0.51.3/rust-grammar-0.24.2`와 규칙 `RUST_ENV_TO_SHELL_COMMAND`를 추가했다.

규칙은 정규 경로의 `std::process::Command::new("sh").arg("-c").arg(std::env::var(...).unwrap())` 구조를 검사한다. 명령 구성 위치를 원본 바이트로 보고한다. 고정 셸 명령과 다른 프로세스에 전달하는 별도 인자는 대조군이다. 별칭 경로, 간접 데이터 흐름과 다른 실행 구조의 탐지 범위는 열어 둔다.

- 고정 Rust 1.90.0 SDK, 기존 보정 문법 준비, `cargo test --locked --offline --release --target x86_64-unknown-linux-gnu --jobs 2`에서 15개 통과. 동일 시험을 부모에 적용하면 잘못된 UTF-8을 포함한 Rust 요청이 전체 오류로 끝난다. 후보는 그 행만 인코딩 미완료로 반환한다. 정상·일치·파싱 미완료·다른 프로필 혼합과 비ASCII 주석 뒤 정확한 위치도 확인했다.
- 부모와 후보의 독립 실행 검사기에서 JavaScript 3개, TypeScript 3개, TSX 3개, Python 4개, Go 4개 보고서를 바이트 단위로 대조했다. 17개가 모두 동일했다.
- M12의 검증된 `itoa@1.0.17` fixture SHA-256 `92ecc6618181def0457392ccd0ee51198e065e016d1d527a7ac1b6dc7c1f09d2`에서 일반 `.rs` 멤버 4개를 같은 요청으로 읽었다. 네 행 모두 상태 0, 탐지 0건이며 각 행의 Run·subject·이름·언어·원본 digest 결합을 독립 대조했다. 관측 0.005초, 보고서 SHA-256 `db2c85b494b284c4debac89211fa4d6cdb8fa7185853cf84bf79fef6bf04cdf4`.

검증 범위는 로컬 검사기와 동결한 입력이다. Cargo 제품 묶음 귀속, 보호 실행, 서명 공급, 실제 Cargo 검역·승격 회귀와 D1 적용은 OPEN이다.
