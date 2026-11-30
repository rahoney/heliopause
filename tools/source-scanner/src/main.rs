use ast_grep_core::tree_sitter::StrDoc;
use ast_grep_core::{AstGrep, Pattern};
use ast_grep_language::SupportLang;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use std::error::Error;
use std::io::{self, Read, Write};
use std::ops::Range;

const SCHEMA: &str = "helox.source-scan/v3";
const PROFILE: &str = env!(
    "HELOX_SOURCE_GRAMMAR_PROFILE",
    "prepare the scanner build with prepare-build.py"
);
const MAX_MESSAGE_BYTES: usize = 1 << 20;
const MAX_SOURCE_BYTES: usize = 200 << 20;
const MAX_FILE_BYTES: usize = 20 << 20;
const MAX_MEMBERS: usize = 10_000;
const MAX_MEMBER_FINDINGS: usize = 32;
const RULE_ID: &str = "JS_DECODE_TO_EVALUATION";
const PATTERN: &str = "eval(atob($INPUT))";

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

struct Member {
    subject: String,
    member: String,
    language: String,
    text: String,
}

#[repr(u8)]
enum Status {
    Complete = 0,
    ParseIncomplete,
    ParserUnavailable,
    UnsupportedLanguage,
    OutputIncomplete,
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

fn member_key(run: &str, input: &Member) -> String {
    let mut hash = Sha256::new();
    hash.update(b"helox.source-member/v3\0");
    for field in [run, &input.subject, &input.member, &input.language] {
        hash.update(field.as_bytes());
        hash.update(b"\0");
    }
    hash.update(format!("{:x}", Sha256::digest(input.text.as_bytes())));
    format!("{:x}", hash.finalize())
}

fn analyze(run: &str, input: Member, rules: &[(SupportLang, Pattern)]) -> ResultRow {
    let mut row = ResultRow {
        key: member_key(run, &input),
        status: Status::UnsupportedLanguage as u8,
        findings: Vec::new(),
    };
    let language = match input.language.as_str() {
        "javascript" => SupportLang::JavaScript,
        "typescript" => SupportLang::TypeScript,
        "tsx" => SupportLang::Tsx,
        _ => return row,
    };
    let Some((_, rule)) = rules.iter().find(|(candidate, _)| *candidate == language) else {
        row.status = Status::ParserUnavailable as u8;
        return row;
    };
    let Ok(document) = StrDoc::try_new(&input.text, language) else {
        row.status = Status::ParserUnavailable as u8;
        return row;
    };
    let parsed = AstGrep::doc(document);
    let root = parsed.root();
    if root.get_inner_node().has_error() {
        row.status = Status::ParseIncomplete as u8;
        return row;
    }
    let mut matches = root.find_all(rule);
    row.findings = matches
        .by_ref()
        .take(MAX_MEMBER_FINDINGS)
        .map(|matched| Finding {
            rule: RULE_ID.to_owned(),
            bytes: matched.range(),
        })
        .collect();
    row.status = if matches.next().is_some() {
        Status::OutputIncomplete as u8
    } else {
        Status::Complete as u8
    };
    row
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

fn rules() -> Result<Vec<(SupportLang, Pattern)>, Box<dyn Error>> {
    Ok([
        SupportLang::JavaScript,
        SupportLang::TypeScript,
        SupportLang::Tsx,
    ]
    .into_iter()
    .map(|language| Pattern::try_new(PATTERN, language).map(|rule| (language, rule)))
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
    let rules = rules()?;
    let mut serialized = ReportBuffer(Vec::new());
    let mut remaining = MAX_SOURCE_BYTES;
    let mut keys = BTreeSet::new();
    write!(
        serialized,
        "{{\"schema\":\"{SCHEMA}\",\"profile\":\"{PROFILE}\",\"run\":"
    )?;
    serde_json::to_writer(&mut serialized, &request.run)?;
    serialized.write_all(b",\"members\":[")?;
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
        remaining -= member.size;
        let mut body = vec![0; member.size];
        input.read_exact(&mut body)?;
        let text = String::from_utf8(body)
            .map_err(|_| io::Error::other("source scan member is not UTF-8"))?;
        let row = analyze(
            &request.run,
            Member {
                subject: member.subject,
                member: member.member,
                language: member.language,
                text,
            },
            &rules,
        );
        if keys.len() != 1 {
            serialized.write_all(b",")?;
        }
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

    fn envelope(batch: Batch) -> Vec<u8> {
        fn write_frame(out: &mut Vec<u8>, value: serde_json::Value) {
            let raw = serde_json::to_vec(&value).unwrap();
            out.extend_from_slice(&(raw.len() as u32).to_be_bytes());
            out.extend_from_slice(&raw);
        }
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
