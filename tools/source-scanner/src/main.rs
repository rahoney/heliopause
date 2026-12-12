use ast_grep_core::matcher::MatcherExt;
use ast_grep_core::ops::Any;
use ast_grep_core::tree_sitter::StrDoc;
use ast_grep_core::{AstGrep, Node, Pattern};
use ast_grep_language::SupportLang;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::borrow::Cow;
use std::collections::BTreeSet;
use std::error::Error;
use std::io::{self, Read, Write};
use std::ops::Range;

mod python_source;

const SCHEMA: &str = "helox.source-scan/v3";
const NPM_PROFILE: &str = env!(
    "HELOX_SOURCE_GRAMMAR_PROFILE",
    "prepare the scanner build with prepare-build.py"
);
const PYTHON_PROFILE: &str = "python-source-rules-v2/ast-grep-0.51.3/python-grammar-1";
const GO_PROFILE: &str = "go-source-rules-v1/ast-grep-0.51.3/go-grammar-0.25.0";
const RUST_PROFILE: &str = "rust-source-rules-v1/ast-grep-0.51.3/rust-grammar-0.24.2";
const HCL_PROFILE: &str = "hcl-source-rules-v1/ast-grep-0.51.3/hcl-grammar-1.1.0";
const MAX_MESSAGE_BYTES: usize = 1 << 20;
const MAX_SOURCE_BYTES: usize = 200 << 20;
const MAX_FILE_BYTES: usize = 20 << 20;
const MAX_MEMBERS: usize = 10_000;
const MAX_MEMBER_FINDINGS: usize = 32;
const RULE_ID: &str = "JS_DECODE_TO_EVALUATION";
const PATTERN: &str = "eval(atob($INPUT))";
const JS_SERVICE_RULE_ID: &str = "JS_SERVICE_ENABLE";
const JS_RULES: &[(&str, &str)] = &[
    (RULE_ID, PATTERN),
    ("JS_ENVIRONMENT_POST", "axios.post($URL, process.env)"),
    ("JS_REMOTE_TEXT_EXECUTION", "eval(await (await fetch($URL)).text())"),
    (JS_SERVICE_RULE_ID, "execFileSync($COMMAND, [$ACTION, $UNIT])"),
];
const PYTHON_RULE_ID: &str = "PYTHON_DECODE_TO_EVALUATION";
const PYTHON_PATTERN: &str = "eval(base64.b64decode($INPUT))";
const SERVICE_RULE_ID: &str = "PYTHON_SERVICE_ENABLE";
const GO_RULE_ID: &str = "GO_ENV_TO_SHELL_COMMAND";
const GO_PATTERN: &str = r#"exec.Command("sh", "-c", os.Getenv($KEY))"#;
const RUST_RULE_ID: &str = "RUST_ENV_TO_SHELL_COMMAND";
const RUST_PATTERN: &str =
    r#"std::process::Command::new("sh").arg("-c").arg(std::env::var($KEY).unwrap())"#;
const HCL_RULE_ID: &str = "HCL_LOCAL_EXEC_VARIABLE_COMMAND";
const HCL_PATTERN: &str = "command = var.$NAME";

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Request {
    schema: String,
    run: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct MemberFrame {
    subject: String,
    member: String,
    language: String,
    size: usize,
}

#[cfg(test)]
struct Member {
    subject: String,
    member: String,
    language: String,
    text: String,
}

#[repr(u8)]
#[derive(Clone, Copy)]
enum Status {
    Complete = 0,
    ParseIncomplete,
    ParserUnavailable,
    UnsupportedLanguage,
    OutputIncomplete,
    EncodingIncomplete,
}

#[derive(Serialize, Deserialize)]
struct Finding {
    rule: String,
    bytes: Range<usize>,
}

#[derive(Serialize, Deserialize)]
struct ResultRow {
    key: String,
    status: u8,
    findings: Vec<Finding>,
}

fn valid_digest(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

fn valid_member(path: &str) -> bool {
    path.len() <= 4096
        && !path.contains(['\\', ':'])
        && !path.chars().any(char::is_control)
        && path.split('/').all(|part| !matches!(part, "" | "." | ".."))
}

fn member_key(run: &str, input: &MemberFrame, body: &[u8]) -> String {
    let mut hash = Sha256::new();
    hash.update(b"helox.source-member/v3\0");
    for field in [run, &input.subject, &input.member, &input.language] {
        hash.update(field.as_bytes());
        hash.update(b"\0");
    }
    hash.update(format!("{:x}", Sha256::digest(body)));
    format!("{:x}", hash.finalize())
}

type Rule = (SupportLang, &'static str, Pattern);

fn language_for_tag(tag: &str) -> Option<SupportLang> {
    match tag {
        "javascript" => Some(SupportLang::JavaScript),
        "typescript" => Some(SupportLang::TypeScript),
        "tsx" => Some(SupportLang::Tsx),
        "python" => Some(SupportLang::Python),
        "go" => Some(SupportLang::Go),
        "rust" => Some(SupportLang::Rust),
        "hcl" => Some(SupportLang::Hcl),
        _ => None,
    }
}

fn analyze(
    run: &str,
    input: MemberFrame,
    language: Option<SupportLang>,
    body: &[u8],
    rules: &[Rule],
) -> io::Result<ResultRow> {
    let mut row = ResultRow {
        key: member_key(run, &input, body),
        status: Status::UnsupportedLanguage as u8,
        findings: Vec::new(),
    };
    if language == Some(SupportLang::Python) {
        analyze_python(body, rules, &mut row);
        return Ok(row);
    }
    // Terraform JSON has its own syntax and does not use the native profile.
    if language == Some(SupportLang::Hcl) && !input.member.ends_with(".tf") {
        return Ok(row);
    }
    let text = match std::str::from_utf8(body) {
        Ok(text) => text,
        Err(_) if matches!(language, Some(SupportLang::Go | SupportLang::Rust | SupportLang::Hcl)) => {
            row.status = Status::EncodingIncomplete as u8;
            return Ok(row);
        }
        Err(_) => return Err(io::Error::other("source scan member is not UTF-8")),
    };
    if let Some(language) = language {
        analyze_text(text, language, rules, &mut row);
    }
    Ok(row)
}

fn analyze_python(body: &[u8], rules: &[Rule], row: &mut ResultRow) {
    let Some(source) = python_source::PythonSource::decode(body, MAX_FILE_BYTES) else {
        row.status = Status::EncodingIncomplete as u8;
        return;
    };
    if source.text.contains('\0') {
        row.status = Status::ParseIncomplete as u8;
        return;
    }
    analyze_text(&source.text, SupportLang::Python, rules, row);
    let ranges: Vec<_> = row.findings.iter().map(|finding| finding.bytes.clone()).collect();
    let Some(original) = source.original_ranges(&ranges) else {
        row.status = Status::ParseIncomplete as u8;
        row.findings.clear();
        return;
    };
    for (finding, bytes) in row.findings.iter_mut().zip(original) {
        finding.bytes = bytes;
    }
}

fn analyze_text(text: &str, language: SupportLang, rules: &[Rule], row: &mut ResultRow) {
    let active: Vec<_> = rules.iter().filter(|(lang, _, _)| *lang == language).collect();
    if active.is_empty() {
        row.status = Status::ParserUnavailable as u8;
        return;
    }
    // Go accepts an implicit semicolon at EOF. The pinned grammar needs a
    // final newline to recognize it after some declarations.
    let parser_text = if language == SupportLang::Go && !text.ends_with('\n') {
        Cow::Owned(format!("{text}\n"))
    } else {
        Cow::Borrowed(text)
    };
    let Ok(document) = StrDoc::try_new(parser_text.as_ref(), language) else {
        row.status = Status::ParserUnavailable as u8;
        return;
    };
    let parsed = AstGrep::doc(document);
    let root = parsed.root();
    if root.get_inner_node().has_error()
        || (language == SupportLang::Hcl && root.children().any(|child| child.kind() == "object"))
    {
        row.status = Status::ParseIncomplete as u8;
        return;
    }
    // Visit the tree once. Several rules can match a node; the limit applies
    // to the whole member, including matches from different rules.
    let any = Any::new(active.iter().map(|(_, _, pattern)| pattern));
    row.status = Status::Complete as u8;
    'nodes: for matched in root.find_all(&any) {
        let node = matched.get_node();
        for &&(_, id, ref pattern) in &active {
            let applies = match id {
                SERVICE_RULE_ID | JS_SERVICE_RULE_ID => matches_service_enable(node, pattern),
                HCL_RULE_ID => is_local_exec_argument(node) && (active.len() == 1 || node.matches(pattern)),
                _ => active.len() == 1 || node.matches(pattern),
            };
            if !applies {
                continue;
            }
            let bytes = node.range();
            if bytes.end > text.len() {
                row.findings.clear();
                row.status = Status::ParseIncomplete as u8;
                return;
            }
            if row.findings.len() == MAX_MEMBER_FINDINGS {
                row.status = Status::OutputIncomplete as u8;
                break 'nodes;
            }
            row.findings.push(Finding { rule: id.to_owned(), bytes });
        }
    }
    row.findings.sort_unstable_by(|a, b| {
        (a.bytes.start, &a.rule, a.bytes.end).cmp(&(b.bytes.start, &b.rule, b.bytes.end))
    });
}

fn matches_service_enable(node: &Node<'_, StrDoc<SupportLang>>, pattern: &Pattern) -> bool {
    let Some(hit) = pattern.match_node(node.clone()) else {
        return false;
    };
    // Quote style does not change a plain string argument's value.
    let literal_is = |name, value: &str| {
        hit.get_env().get_match(name).is_some_and(|arg| {
            let text = arg.text();
            let unquoted = |quote| text.strip_prefix(quote).and_then(|s| s.strip_suffix(quote));
            arg.kind() == "string" && (unquoted('"') == Some(value) || unquoted('\'') == Some(value))
        })
    };
    literal_is("COMMAND", "systemctl") && literal_is("ACTION", "enable")
}

fn is_local_exec_argument(attribute: &Node<'_, StrDoc<SupportLang>>) -> bool {
    let Some(body) = attribute.parent().filter(|node| node.kind() == "body") else {
        return false;
    };
    let Some(block) = body.parent().filter(|node| node.kind() == "block") else {
        return false;
    };
    let mut header = block
        .children()
        .take_while(|node| node.kind() != "block_start")
        .filter(|node| matches!(node.kind().as_ref(), "identifier" | "string_lit"));
    header.next().is_some_and(|name| name.text() == "provisioner")
        && header.next().is_some_and(|label| label.text() == r#""local-exec""#)
        && header.next().is_none()
}

fn valid_run(value: &str) -> bool {
    value.strip_prefix("run_").is_some_and(|run| {
        run.len() == 26
            && run
                .bytes()
                .all(|byte| byte.is_ascii_lowercase() || (b'2'..=b'7').contains(&byte))
            && b"aeimquy4".contains(&run.as_bytes()[25])
    })
}

fn rules(profile: &str) -> Result<Vec<Rule>, Box<dyn Error>> {
    if profile == NPM_PROFILE {
        let mut rules = Vec::new();
        for language in [SupportLang::JavaScript, SupportLang::TypeScript, SupportLang::Tsx] {
            for &(id, pattern) in JS_RULES {
                rules.push((language, id, Pattern::try_new(pattern, language)?));
            }
        }
        return Ok(rules);
    }
    let definitions: &[_] = match profile {
        PYTHON_PROFILE => &[
            (SupportLang::Python, PYTHON_RULE_ID, PYTHON_PATTERN),
            (
                SupportLang::Python,
                "PYTHON_ENVIRONMENT_POST",
                "requests.post($URL, $$$BEFORE, data=os.environ.copy(), $$$AFTER)",
            ),
            (
                SupportLang::Python,
                "PYTHON_REMOTE_TEXT_EXECUTION",
                "exec(requests.get($URL, $$$OPTIONS).text)",
            ),
            (
                SupportLang::Python,
                SERVICE_RULE_ID,
                "subprocess.run([$COMMAND, $ACTION, $UNIT], $$$OPTIONS)",
            ),
        ],
        GO_PROFILE => &[(SupportLang::Go, GO_RULE_ID, GO_PATTERN)],
        RUST_PROFILE => &[(SupportLang::Rust, RUST_RULE_ID, RUST_PATTERN)],
        HCL_PROFILE => &[(SupportLang::Hcl, HCL_RULE_ID, HCL_PATTERN)],
        _ => return Err(io::Error::other("unknown source scan profile").into()),
    };
    Ok(definitions
        .iter()
        .map(|&(language, id, pattern)| {
            let rule = if language == SupportLang::Hcl {
                Pattern::contextual(pattern, "attribute", language)
            } else {
                Pattern::try_new(pattern, language)
            };
            rule.map(|rule| {
                let rule = if language == SupportLang::Python && id != PYTHON_RULE_ID {
                    // Ignore punctuation around optional arguments, including commas.
                    rule.with_strictness(ast_grep_core::MatchStrictness::Relaxed)
                } else {
                    rule
                };
                (language, id, rule)
            })
        })
        .collect::<Result<Vec<_>, _>>()?)
}

fn frame<T: serde::de::DeserializeOwned>(input: &mut impl Read) -> io::Result<Option<T>> {
    let mut encoded = [0; 4];
    input.read_exact(&mut encoded)?;
    let size = u32::from_be_bytes(encoded) as usize;
    if size == 0 {
        return Ok(None);
    }
    if size > MAX_MESSAGE_BYTES {
        return Err(io::Error::other(
            "source scanner metadata frame exceeds its byte limit",
        ));
    }
    let mut bytes = vec![0; size];
    input.read_exact(&mut bytes)?;
    let value = serde_json::from_slice(&bytes)
        .map_err(|_| io::Error::other("invalid source scanner metadata frame"))?;
    Ok(Some(value))
}

fn scan_stream(mut input: impl Read) -> Result<Vec<u8>, Box<dyn Error>> {
    let request: Request =
        frame(&mut input)?.ok_or_else(|| io::Error::other("missing source scan request"))?;
    if request.schema != SCHEMA || !valid_run(&request.run) {
        return Err(io::Error::other("invalid source scan request").into());
    }
    let mut serialized = ReportBuffer(Vec::new());
    let mut remaining = MAX_SOURCE_BYTES;
    let mut keys = BTreeSet::new();
    let mut report_profile = None;
    let mut query_rules = Vec::new();
    while let Some(member) = frame::<MemberFrame>(&mut input)? {
        if !valid_digest(&member.subject)
            || !valid_member(&member.member)
            || member.language.contains('\0')
            || member.size > MAX_FILE_BYTES
            || member.size > remaining
            || keys.len() == MAX_MEMBERS
            || !keys.insert((member.subject.clone(), member.member.clone()))
        {
            return Err(io::Error::other("invalid or duplicate scan member").into());
        }
        let language = language_for_tag(&member.language);
        let member_profile = match language {
            Some(SupportLang::Python) => PYTHON_PROFILE,
            Some(SupportLang::Go) => GO_PROFILE,
            Some(SupportLang::Rust) => RUST_PROFILE,
            Some(SupportLang::Hcl) => HCL_PROFILE,
            _ => NPM_PROFILE,
        };
        // The caller independently checks the profile against its verified
        // inventory. A single v3 report describes exactly one profile.
        if let Some(profile) = report_profile {
            if profile != member_profile {
                return Err(io::Error::other("source scan members mix report profiles").into());
            }
            serialized.write_all(b",")?;
        } else {
            report_profile = Some(member_profile);
            query_rules = rules(member_profile)?;
            write!(
                serialized,
                "{{\"schema\":\"{SCHEMA}\",\"profile\":\"{member_profile}\",\"run\":"
            )?;
            serde_json::to_writer(&mut serialized, &request.run)?;
            serialized.write_all(b",\"members\":[")?;
        }
        remaining -= member.size;
        let mut body = vec![0; member.size];
        input.read_exact(&mut body)?;
        let row = analyze(&request.run, member, language, &body, &query_rules)?;
        serde_json::to_writer(&mut serialized, &row)?;
    }
    if keys.is_empty() || input.read(&mut [0])? != 0 {
        return Err(io::Error::other("source scan requires a complete terminated input").into());
    }
    serialized.write_all(b"]}")?;
    Ok(serialized.0)
}

struct ReportBuffer(Vec<u8>);

impl Write for ReportBuffer {
    fn write(&mut self, part: &[u8]) -> io::Result<usize> {
        if part.len() > MAX_MESSAGE_BYTES - self.0.len() {
            return Err(io::Error::other(
                "source scan report exceeds its byte limit",
            ));
        }
        self.0.extend_from_slice(part);
        Ok(part.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn main() -> Result<(), Box<dyn Error>> {
    if std::env::args_os().len() != 1 {
        return Err(io::Error::other("source scan accepts one data stream").into());
    }
    let output = scan_stream(io::stdin().lock())?;
    io::stdout().lock().write_all(&output)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[derive(Deserialize)]
    struct TestReport {
        profile: String,
        members: Vec<ResultRow>,
    }

    struct Batch {
        run: String,
        members: Vec<Member>,
    }

    fn batch(language: &str, text: &str) -> Batch {
        Batch {
            run: format!("run_{}", "a".repeat(26)),
            members: vec![Member {
                subject: "a".repeat(64),
                member: "index.js".to_owned(),
                language: language.to_owned(),
                text: text.to_owned(),
            }],
        }
    }

    fn write_frame(out: &mut Vec<u8>, value: serde_json::Value) {
        let raw = serde_json::to_vec(&value).unwrap();
        out.extend_from_slice(&(raw.len() as u32).to_be_bytes());
        out.extend_from_slice(&raw);
    }

    fn envelope(batch: Batch) -> Vec<u8> {
        let mut payload = Vec::new();
        write_frame(
            &mut payload,
            serde_json::json!({"schema": SCHEMA, "run": batch.run}),
        );
        for member in batch.members {
            write_frame(
                &mut payload,
                serde_json::json!({
                    "member": member.member, "subject": member.subject, "language": member.language,
                    "size": member.text.len(),
                }),
            );
            payload.extend_from_slice(member.text.as_bytes());
        }
        payload.extend_from_slice(&[0; 4]);
        payload
    }

    fn scan(batch: Batch) -> Result<TestReport, Box<dyn Error>> {
        Ok(serde_json::from_slice(&scan_stream(
            envelope(batch).as_slice(),
        )?)?)
    }

    #[test]
    fn python_report_keeps_original_bytes_and_distinguishes_incomplete_encoding() {
        let run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa";
        let subject = "a".repeat(64);
        let samples: &[(&str, &[u8], Status)] = &[
            (
                "found.py",
                b"# coding: latin-1\r\nlabel = 'caf\xe9'\r\nvalue = eval(base64.b64decode(DATA))\r\n",
                Status::Complete,
            ),
            ("unknown.py", b"# coding: cp1252\nvalue = 1\n", Status::EncodingIncomplete),
            ("invalid.py", b"def broken(:\n", Status::ParseIncomplete),
            ("nul.py", b"value = 1\x00\n", Status::ParseIncomplete),
            ("control.py", b"base64.b64decode(DATA)\n", Status::Complete),
        ];
        let mut input = Vec::new();
        write_frame(&mut input, serde_json::json!({"schema": SCHEMA, "run": run}));
        for &(path, body, _) in samples {
            write_frame(
                &mut input,
                serde_json::json!({"subject": subject, "member": path, "language": "python", "size": body.len()}),
            );
            input.extend_from_slice(body);
        }
        input.extend_from_slice(&[0; 4]);
        let output = scan_stream(&input[..]).unwrap();
        let report: TestReport = serde_json::from_slice(&output).unwrap();
        assert_eq!(report.profile, PYTHON_PROFILE);
        assert_eq!(report.members.len(), samples.len());
        for ((path, body, status), row) in samples.iter().zip(&report.members) {
            let raw_digest = format!("{:x}", Sha256::digest(body));
            let binding = ["helox.source-member/v3", run, &subject, path, "python", &raw_digest];
            let expected = format!("{:x}", Sha256::digest(binding.join("\0")));
            assert_eq!(row.key, expected);
            assert_eq!(row.status, *status as u8, "{path}");
            if *path == "found.py" {
                assert_eq!(row.findings.len(), 1);
                assert_eq!(row.findings[0].rule, PYTHON_RULE_ID);
                assert_eq!(&body[row.findings[0].bytes.clone()], b"eval(base64.b64decode(DATA))");
            } else {
                assert!(row.findings.is_empty());
            }
        }
    }

    #[test]
    fn python_rules_share_one_member_budget_and_report_original_byte_offsets() {
        let samples = [
            ("PYTHON_REMOTE_TEXT_EXECUTION", "exec(requests.get(destination).text)"),
            ("PYTHON_ENVIRONMENT_POST", "requests.post(destination, data=os.environ.copy())"),
            ("PYTHON_SERVICE_ENABLE", r#"subprocess.run(["systemctl", "enable", fixture_unit])"#),
            (PYTHON_RULE_ID, "eval(base64.b64decode(data))"),
        ];
        let mut text = String::from("# fixture é\r\n");
        for (_, source) in samples {
            text.push_str(source);
            text.push_str("\r\n");
        }
        let run = |s: &str| scan(batch("python", s)).unwrap().members.remove(0);
        let row = run(&text);
        assert_eq!(row.status, Status::Complete as u8);
        assert_eq!(row.findings.len(), samples.len());
        for (hit, (id, source)) in row.findings.iter().zip(samples) {
            assert_eq!(hit.rule, id);
            assert_eq!(&text[hit.bytes.clone()], source);
        }
        let options = run(concat!(
            "requests.post(destination, timeout=2, data=os.environ.copy())\n",
            "exec(requests.get(destination, timeout=2).text)\n",
            "subprocess.run(['systemctl', 'enable', unit], check=True)\n",
        ));
        assert_eq!(options.status, Status::Complete as u8);
        assert_eq!(options.findings.len(), 3);
        let at_limit = text.repeat(MAX_MEMBER_FINDINGS / samples.len());
        assert_eq!(run(&at_limit).status, Status::Complete as u8);
        let partial = run(&(at_limit + samples[0].1));
        assert_eq!(partial.status, Status::OutputIncomplete as u8);
        assert_eq!(partial.findings.len(), MAX_MEMBER_FINDINGS);
        let control = run("requests.post(destination, data=metrics)\ntext = requests.get(destination).text\nsubprocess.run(['systemctl', 'status', unit])\n");
        assert_eq!(control.status, Status::Complete as u8);
        assert!(control.findings.is_empty());
    }

    #[test]
    fn selects_one_profile_for_each_request() {
        let npm_rules = rules(NPM_PROFILE).unwrap();
        for language in [SupportLang::JavaScript, SupportLang::TypeScript, SupportLang::Tsx] {
            assert_eq!(
                npm_rules.iter().filter(|r| r.0 == language).map(|r| r.1).collect::<Vec<_>>(),
                [RULE_ID, "JS_ENVIRONMENT_POST", "JS_REMOTE_TEXT_EXECUTION", JS_SERVICE_RULE_ID]
            );
        }
        assert_eq!(rules(PYTHON_PROFILE).unwrap().iter().map(|rule| rule.1).collect::<Vec<_>>(), [PYTHON_RULE_ID, "PYTHON_ENVIRONMENT_POST", "PYTHON_REMOTE_TEXT_EXECUTION", "PYTHON_SERVICE_ENABLE"]);
        let mut npm = batch("javascript", "const x = 1;");
        for language in ["typescript", "tsx"] {
            let mut member = batch(language, "export const x: number = 1;").members.remove(0);
            member.member = format!("index.{language}");
            npm.members.push(member);
        }
        let report = scan(npm).unwrap();
        assert_eq!(report.profile, NPM_PROFILE);
        assert_eq!(report.members.len(), 3);
        assert!(
            report.members.iter().all(|row| row.status == Status::Complete as u8)
        );

        let report = scan(batch("python", "value = 1")).unwrap();
        assert_eq!(report.profile, PYTHON_PROFILE);
        assert_eq!(report.members[0].status, Status::Complete as u8);

        for (first, second) in [
            ("javascript", "python"),
            ("python", "typescript"),
            ("go", "javascript"),
            ("python", "go"),
            ("rust", "go"),
            ("javascript", "rust"),
            ("hcl", "rust"),
            ("javascript", "hcl"),
            ("python", "unknown"),
        ] {
            let mut mixed = batch(first, "");
            let mut other = batch(second, "").members.remove(0);
            other.member = "second".to_owned();
            mixed.members.push(other);
            let error = scan_stream(envelope(mixed).as_slice()).unwrap_err();
            assert!(error.to_string().contains("mix report profiles"));
        }
    }

    #[test]
    fn go_report_binds_exact_members_and_distinguishes_incomplete_source() {
        let run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa";
        let subject = "a".repeat(64);
        let matched = br#"exec.Command("sh", "-c", os.Getenv("FIXTURE"))"#;
        let samples: &[(&str, &[u8], Status, bool)] = &[
            (
                "matching.go",
                b"package fixture\nvar cmd = exec.Command(\"sh\", \"-c\", os.Getenv(\"FIXTURE\"))\n",
                Status::Complete,
                true,
            ),
            (
                "separate-arguments.go",
                b"package fixture\nvar cmd = exec.Command(\"worker\", \"--value\", os.Getenv(\"FIXTURE\"))\n",
                Status::Complete,
                false,
            ),
            (
                "constant-command.go",
                b"package fixture\nvar cmd = exec.Command(\"sh\", \"-c\", \"fixed\")\n",
                Status::Complete,
                false,
            ),
            (
                "generated-without-final-newline.go",
                b"package fixture\nconst (\n    description = \"example\"\n)",
                Status::Complete,
                false,
            ),
            (
                "matching-without-final-newline.go",
                b"package fixture\nvar cmd = exec.Command(\"sh\", \"-c\", os.Getenv(\"FIXTURE\"))",
                Status::Complete,
                true,
            ),
            (
                "broken.go",
                b"package fixture\nvar cmd = (",
                Status::ParseIncomplete,
                false,
            ),
            (
                "encoding.go",
                b"package fixture\n// \xff",
                Status::EncodingIncomplete,
                false,
            ),
        ];
        let mut input = Vec::new();
        write_frame(&mut input, serde_json::json!({"schema": SCHEMA, "run": run}));
        for &(member, body, _, _) in samples {
            write_frame(
                &mut input,
                serde_json::json!({
                    "member": member, "subject": subject, "language": "go", "size": body.len(),
                }),
            );
            input.extend_from_slice(body);
        }
        input.extend_from_slice(&[0; 4]);
        let result = scan_stream(input.as_slice()).unwrap();
        let report: TestReport = serde_json::from_slice(&result).unwrap();
        assert_eq!(report.profile, GO_PROFILE);
        assert_eq!(report.members.len(), samples.len());
        for (&(member, body, status, want_match), row) in samples.iter().zip(&report.members) {
            let digest = format!("{:x}", Sha256::digest(body));
            let binding = ["helox.source-member/v3", run, &subject, member, "go", &digest];
            assert_eq!(row.key, format!("{:x}", Sha256::digest(binding.join("\0"))));
            assert_eq!(row.status, status as u8, "{member}");
            assert_eq!(row.findings.len(), usize::from(want_match), "{member}");
            if want_match {
                let finding = &row.findings[0];
                assert_eq!(finding.rule, GO_RULE_ID);
                assert_eq!(&body[finding.bytes.clone()], matched);
            }
        }
    }

    #[test]
    fn rust_report_distinguishes_shell_arguments_and_incomplete_source() {
        let run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa";
        let subject = "b".repeat(64);
        let matched = br#"std::process::Command::new("sh").arg("-c").arg(std::env::var("FIXTURE").unwrap())"#;
        let samples: &[(&str, &[u8], Status, bool)] = &[
            (
                "build.rs",
                "// éclair\nfn main() { std::process::Command::new(\"sh\").arg(\"-c\").arg(std::env::var(\"FIXTURE\").unwrap()); }".as_bytes(),
                Status::Complete,
                true,
            ),
            (
                "src/argument.rs",
                br#"fn main() { std::process::Command::new("worker").arg("--value").arg(std::env::var("FIXTURE").unwrap()); }"#,
                Status::Complete,
                false,
            ),
            (
                "src/literal.rs",
                br#"fn main() { std::process::Command::new("sh").arg("-c").arg("fixed"); }"#,
                Status::Complete,
                false,
            ),
            ("src/broken.rs", b"fn main( {", Status::ParseIncomplete, false),
            ("src/encoding.rs", b"// \xff", Status::EncodingIncomplete, false),
        ];
        let mut input = Vec::new();
        write_frame(&mut input, serde_json::json!({"schema": SCHEMA, "run": run}));
        for &(member, body, _, _) in samples {
            write_frame(
                &mut input,
                serde_json::json!({
                    "member": member, "subject": subject, "language": "rust", "size": body.len(),
                }),
            );
            input.extend_from_slice(body);
        }
        input.extend_from_slice(&[0; 4]);
        let report: TestReport = serde_json::from_slice(&scan_stream(&input[..]).unwrap()).unwrap();
        assert_eq!(report.profile, "rust-source-rules-v1/ast-grep-0.51.3/rust-grammar-0.24.2");
        assert_eq!(report.members.len(), samples.len());
        for (&(member, body, status, want_match), row) in samples.iter().zip(&report.members) {
            let digest = format!("{:x}", Sha256::digest(body));
            let binding = ["helox.source-member/v3", run, &subject, member, "rust", &digest];
            assert_eq!(row.key, format!("{:x}", Sha256::digest(binding.join("\0"))));
            assert_eq!(row.status, status as u8, "{member}");
            assert_eq!(row.findings.len(), usize::from(want_match), "{member}");
            if want_match {
                assert_eq!(row.findings[0].rule, "RUST_ENV_TO_SHELL_COMMAND");
                assert_eq!(&body[row.findings[0].bytes.clone()], matched);
            }
        }
    }

    #[test]
    fn hcl_report_binds_native_members_and_matches_direct_local_exec_input() {
        let run = "run_aaaaaaaaaaaaaaaaaaaaaaaaaa";
        let subject = "c".repeat(64);
        let matched = b"command = var.fixture";
        let samples: &[(&str, &[u8], Status, bool)] = &[
            (
                "modules/fixture/main.tf",
                r#"# café
resource "terraform_data" "fixture" {
  provisioner "local-exec" {
    working_dir = path.module
    command = var.fixture
    quiet = true
  }
}
"#.as_bytes(),
                Status::Complete,
                true,
            ),
            (
                "literal.tf",
                br#"resource "terraform_data" "fixture" {
  provisioner "local-exec" {
    command = "fixed"
  }
}
"#,
                Status::Complete,
                false,
            ),
            (
                "ordinary-attribute.tf",
                b"locals { command = var.fixture }\n",
                Status::Complete,
                false,
            ),
            (
                "indirect-variable.tf",
                br#"provisioner "local-exec" {
  command = "${var.fixture}"
}
"#,
                Status::Complete,
                false,
            ),
            (
                "other-provisioner.tf",
                br#"provisioner "remote-exec" {
  command = var.fixture
}
"#,
                Status::Complete,
                false,
            ),
            (
                "other-expression.tf",
                br#"provisioner "local-exec" {
  command = var.fixture != null ? "one" : "two"
}
"#,
                Status::Complete,
                false,
            ),
            ("broken.tf", b"locals { value = ", Status::ParseIncomplete, false),
            ("encoding.tf", b"# \xff", Status::EncodingIncomplete, false),
            ("nul.tf", b"locals { value = 1 }\x00\n", Status::ParseIncomplete, false),
            (
                "configuration.tf.json",
                br#"{"locals":{"value":"fixture"}}"#,
                Status::UnsupportedLanguage,
                false,
            ),
            (
                "json-in-native.tf",
                br#"{"locals":{"value":"fixture"}}"#,
                Status::ParseIncomplete,
                false,
            ),
        ];
        let mut input = Vec::new();
        write_frame(&mut input, serde_json::json!({"schema": SCHEMA, "run": run}));
        for &(member, body, _, _) in samples {
            write_frame(
                &mut input,
                serde_json::json!({
                    "member": member, "subject": subject, "language": "hcl", "size": body.len(),
                }),
            );
            input.extend_from_slice(body);
        }
        input.extend_from_slice(&[0; 4]);
        let report: TestReport = serde_json::from_slice(&scan_stream(&input[..]).unwrap()).unwrap();
        assert_eq!(report.profile, "hcl-source-rules-v1/ast-grep-0.51.3/hcl-grammar-1.1.0");
        assert_eq!(report.members.len(), samples.len());
        for (&(member, body, status, want_match), row) in samples.iter().zip(&report.members) {
            let digest = format!("{:x}", Sha256::digest(body));
            let binding = ["helox.source-member/v3", run, &subject, member, "hcl", &digest];
            assert_eq!(row.key, format!("{:x}", Sha256::digest(binding.join("\0"))));
            assert_eq!(row.status, status as u8, "{member}");
            assert_eq!(row.findings.len(), usize::from(want_match), "{member}");
            if want_match {
                assert_eq!(row.findings[0].rule, "HCL_LOCAL_EXEC_VARIABLE_COMMAND");
                assert_eq!(&body[row.findings[0].bytes.clone()], matched);
            }
        }
    }

    #[test]
    fn parses_starred_python_tuple_values_and_rejects_malformed_double_star() {
        for text in [
            "def fixture():\n    return *[1] * 3, *values\n",
            "head, *tail = endpoint, *[]\n",
            "def fixture():\n    return head, *([None] * 4)\n",
        ] {
            let report = scan(batch("python", text)).unwrap();
            assert_eq!(report.members[0].status, Status::Complete as u8, "{text}");
        }
        let report = scan(batch("python", "def fixture():\n    return **values,\n")).unwrap();
        assert_eq!(report.members[0].status, Status::ParseIncomplete as u8);
    }

    #[test]
    fn parses_large_member_as_one_document_and_rejects_truncation() {
        let text = format!("// {}\neval(atob(example));", "a".repeat(MAX_MESSAGE_BYTES));
        let payload = envelope(batch("javascript", &text));
        assert!(scan_stream(&payload[..payload.len() - 10]).is_err());
        let mut trailing = payload.clone();
        trailing.push(1);
        assert!(scan_stream(trailing.as_slice()).is_err());
        let report = scan(batch("javascript", &text)).unwrap();
        assert_eq!(report.members[0].status, Status::Complete as u8);
        assert_eq!(report.members[0].findings.len(), 1);
    }

    #[test]
    fn complete_report_fits_the_maximum_member_count() {
        let mut input = batch("javascript", "const fixture = true;");
        input.members = (0..MAX_MEMBERS)
            .map(|index| Member {
                subject: "a".repeat(64),
                member: format!("{}-{index}.js", "f".repeat(4020)),
                language: "javascript".to_owned(),
                text: "const fixture = true;".to_owned(),
            })
            .collect();
        let output = scan_stream(envelope(input).as_slice()).unwrap();
        assert!(output.len() <= MAX_MESSAGE_BYTES);
        let report: TestReport = serde_json::from_slice(&output).unwrap();
        assert_eq!(report.members.len(), MAX_MEMBERS);
        assert!(report
            .members
            .iter()
            .all(|row| row.status == Status::Complete as u8));
        assert_ne!(report.members[0].key, report.members[1].key);
    }

    #[test]
    fn parses_generic_import_return_and_readonly_mapped_key() {
        for language in ["typescript", "tsx"] {
            for source in [
                "export declare function example<T>(): import(\"fixture\").Observable<T>;",
                "type Flags = { [K in keyof readonly any[]]?: boolean };",
            ] {
                let report = scan(batch(language, source)).unwrap();
                assert_eq!(report.members[0].status, Status::Complete as u8, "{source}");
            }
        }
    }

    #[test]
    fn refuses_oversized_metadata_and_member_before_reading_body() {
        let too_much_metadata = ((MAX_MESSAGE_BYTES + 1) as u32).to_be_bytes();
        let error = scan_stream(too_much_metadata.as_slice()).unwrap_err();
        assert!(error.to_string().contains("metadata frame exceeds"));

        let run = format!("run_{}", "a".repeat(26));
        let request =
            serde_json::to_vec(&serde_json::json!({"schema": SCHEMA, "run": run})).unwrap();
        let member = serde_json::to_vec(&serde_json::json!({
            "member": "index.js", "subject": "a".repeat(64), "language": "javascript",
            "size": MAX_FILE_BYTES + 1,
        }))
        .unwrap();
        let mut payload = Vec::new();
        for frame in [request, member] {
            payload.extend_from_slice(&(frame.len() as u32).to_be_bytes());
            payload.extend_from_slice(&frame);
        }
        let error = scan_stream(payload.as_slice()).unwrap_err();
        assert!(
            error
                .to_string()
                .contains("invalid or duplicate scan member")
        );
    }

    #[test]
    fn npm_rules_distinguish_direct_actions_from_ordinary_uses() {
        for language in ["javascript", "typescript", "tsx"] {
            let text = concat!(
                "async function sample() { /* 한글 */ ",
                "axios.post(endpoint, process.env); ",
                "eval(await (await fetch(endpoint)).text()); ",
                "execFileSync('systemctl', ['enable', unit]); ",
                "eval(atob(encoded)); }"
            );
            let report = scan(batch(language, text)).unwrap();
            let row = &report.members[0];
            assert_eq!(row.status, Status::Complete as u8);
            let locations: Vec<_> = row.findings.iter()
                .map(|hit| (hit.rule.as_str(), &text[hit.bytes.clone()])).collect();
            assert_eq!(locations, [
                ("JS_ENVIRONMENT_POST", "axios.post(endpoint, process.env)"),
                ("JS_REMOTE_TEXT_EXECUTION", "eval(await (await fetch(endpoint)).text())"),
                (JS_SERVICE_RULE_ID, "execFileSync('systemctl', ['enable', unit])"),
                (RULE_ID, "eval(atob(encoded))"),
            ]);
            let ordinary = concat!(
                "async function sample(){axios.post(endpoint,payload);",
                "const mode=process.env.NODE_ENV;const text=await (await fetch(endpoint)).text();",
                "execFileSync('systemctl',['status',unit]);execFileSync(other,['enable',unit]);",
                "const decoded=atob(encoded);return text;}"
            );
            let clean = scan(batch(language, ordinary)).unwrap();
            assert_eq!(clean.members[0].status, Status::Complete as u8);
            assert!(clean.members[0].findings.is_empty());
        }
    }

    #[test]
    fn findings_use_bounded_ranges_and_measured_input() {
        let text = "// fixture\neval(atob(encoded));\n";
        for language in ["javascript", "typescript", "tsx"] {
            let report = scan(batch(language, text)).unwrap();
            let row = &report.members[0];
            assert_eq!(row.status, Status::Complete as u8);
            if language == "javascript" {
                assert_eq!(
                    row.key,
                    "fa362d7831459bcfed42c9ad8845c51caa75d47fa0968fb6d69b91b08c2ed730"
                );
            }
            assert_eq!(row.findings.len(), 1);
            assert_eq!(row.findings[0].rule, RULE_ID);
            assert_eq!(&text[row.findings[0].bytes.clone()], "eval(atob(encoded))");
        }
        let decoded = scan(batch("javascript", "const decoded = atob(example);")).unwrap();
        assert!(decoded.members[0].findings.is_empty());
    }

    #[test]
    fn distinguishes_malformed_unsupported_and_truncated_results() {
        let malformed = scan(batch("typescript", "function example() {\nreturn 0;\n")).unwrap();
        assert_eq!(malformed.members[0].status, Status::ParseIncomplete as u8);
        let unsupported = scan(batch("unknown", "fixture")).unwrap();
        assert_eq!(unsupported.members[0].status, Status::UnsupportedLanguage as u8);
        let repeated = "eval(atob(example));\n".repeat(MAX_MEMBER_FINDINGS + 1);
        let truncated = scan(batch("javascript", &repeated)).unwrap();
        assert_eq!(truncated.members[0].status, Status::OutputIncomplete as u8);
        assert_eq!(truncated.members[0].findings.len(), MAX_MEMBER_FINDINGS);
    }

    #[test]
    fn refuses_duplicate_members_outside_paths_and_noncanonical_run_identity() {
        let mut duplicate = batch("javascript", "");
        duplicate
            .members
            .push(batch("javascript", "").members.remove(0));
        assert!(scan(duplicate).is_err());
        let mut outside = batch("javascript", "");
        outside.members[0].member = "../outside.js".to_owned();
        assert!(scan(outside).is_err());
        let mut noncanonical = batch("javascript", "");
        noncanonical.run.pop();
        noncanonical.run.push('z');
        assert!(scan(noncanonical).is_err());
    }
}
