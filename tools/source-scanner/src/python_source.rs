use std::borrow::Cow;
use std::ops::Range;

const UTF8_MARK: &[u8] = b"\xef\xbb\xbf";

#[derive(Clone, Copy, PartialEq)]
enum Codec {
    Utf8,
    Ascii,
    Latin1,
}

pub struct PythonSource<'a> {
    pub text: Cow<'a, str>,
    raw: &'a [u8],
    mark_size: usize,
    codec: Codec,
}

impl<'a> PythonSource<'a> {
    pub fn decode(raw: &'a [u8], max_bytes: usize) -> Option<Self> {
        let source = raw.strip_prefix(UTF8_MARK).unwrap_or(raw);
        let mark_size = raw.len() - source.len();
        let (first, remaining) = physical_line(source);
        let first_trimmed = trim_indent(first);
        let mut declaration = coding_name(first_trimmed);
        if declaration.is_none() && (first_trimmed.is_empty() || first_trimmed[0] == b'#') {
            declaration = coding_name(trim_indent(physical_line(remaining).0));
        }
        let codec = declared_codec(declaration, mark_size != 0)?;
        let text = match codec {
            Codec::Ascii if !source.is_ascii() => return None,
            Codec::Utf8 | Codec::Ascii => {
                let valid = std::str::from_utf8(source).ok()?;
                if source.contains(&b'\r') {
                    Cow::Owned(normalized(valid.chars(), source, 0, max_bytes)?)
                } else {
                    Cow::Borrowed(valid)
                }
            }
            Codec::Latin1 => Cow::Owned(normalized(
                source.iter().copied().map(char::from),
                source,
                source.iter().filter(|&&byte| !byte.is_ascii()).count(),
                max_bytes,
            )?),
        };
        if text.len() > max_bytes {
            return None;
        }
        Some(Self {
            text,
            raw,
            mark_size,
            codec,
        })
    }

    // Only requested boundaries are stored. The original input is traversed
    // once even if a rule matches many locations near the end of a document.
    pub fn original_ranges(&self, ranges: &[Range<usize>]) -> Option<Vec<Range<usize>>> {
        if ranges.is_empty() {
            return Some(Vec::new());
        }
        let mut boundaries = Vec::with_capacity(ranges.len() * 2);
        for (index, range) in ranges.iter().enumerate() {
            if range.start >= range.end
                || !self.text.is_char_boundary(range.start)
                || !self.text.is_char_boundary(range.end)
            {
                return None;
            }
            boundaries.push((range.start, index, false));
            boundaries.push((range.end, index, true));
        }
        boundaries.sort_unstable();
        let mut result = vec![0..0; ranges.len()];
        let mut next = 0;
        let mut raw_index = self.mark_size;
        for (offset, character) in self
            .text
            .char_indices()
            .chain(std::iter::once((self.text.len(), '\0')))
        {
            while let Some(&(requested, index, end)) = boundaries.get(next) {
                if requested != offset {
                    break;
                }
                if end {
                    result[index].end = raw_index;
                } else {
                    result[index].start = raw_index;
                }
                next += 1;
            }
            if next == boundaries.len() {
                return Some(result);
            }
            let byte = *self.raw.get(raw_index)?;
            raw_index += if byte == b'\r' && character == '\n' {
                1 + usize::from(self.raw.get(raw_index + 1) == Some(&b'\n'))
            } else if self.codec == Codec::Utf8 {
                character.len_utf8()
            } else {
                1
            };
        }
        None
    }
}

fn physical_line(value: &[u8]) -> (&[u8], &[u8]) {
    let Some(end) = value.iter().position(|byte| matches!(byte, b'\r' | b'\n')) else {
        return (value, &[]);
    };
    let width = 1 + usize::from(value[end] == b'\r' && value.get(end + 1) == Some(&b'\n'));
    (&value[..end], &value[end + width..])
}

fn trim_indent(line: &[u8]) -> &[u8] {
    let start = line
        .iter()
        .position(|byte| !matches!(byte, b' ' | b'\t' | 0x0c))
        .unwrap_or(line.len());
    &line[start..]
}

fn coding_name(comment: &[u8]) -> Option<&[u8]> {
    if comment.first() != Some(&b'#') {
        return None;
    }
    for (index, marker) in comment.windows(7).enumerate() {
        if &marker[..6] != b"coding" || !matches!(marker[6], b':' | b'=') {
            continue;
        }
        let rest = &comment[index + 7..];
        let start = rest
            .iter()
            .position(|byte| !matches!(byte, b' ' | b'\t'))
            .unwrap_or(rest.len());
        let label = &rest[start..];
        let size = label
            .iter()
            .take_while(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.'))
            .count();
        if size != 0 {
            return Some(&label[..size]);
        }
    }
    None
}

fn declared_codec(label: Option<&[u8]>, marked: bool) -> Option<Codec> {
    let Some(label) = label else {
        return Some(Codec::Utf8);
    };
    if label.len() > 64 {
        return None;
    }
    let name = std::str::from_utf8(label)
        .ok()?
        .to_ascii_lowercase()
        .replace('_', "-");
    if marked && !matches!(name.as_str(), "utf-8" | "utf-8-sig") {
        return None;
    }
    match name.as_str() {
        "utf-8" | "utf8" | "utf-8-sig" => Some(Codec::Utf8),
        "ascii" | "us-ascii" | "646" => Some(Codec::Ascii),
        "latin-1" | "latin1" | "iso-8859-1" | "iso8859-1" | "l1" | "cp819" => Some(Codec::Latin1),
        _ => None,
    }
}

fn normalized(
    characters: impl Iterator<Item = char>,
    raw: &[u8],
    extra_bytes: usize,
    max_bytes: usize,
) -> Option<String> {
    let crlf = raw.windows(2).filter(|pair| *pair == b"\r\n").count();
    let size = raw.len().checked_sub(crlf)?.checked_add(extra_bytes)?;
    if size > max_bytes {
        return None;
    }
    let mut output = String::with_capacity(size);
    let mut characters = characters.peekable();
    while let Some(mut character) = characters.next() {
        if character == '\r' {
            if characters.peek() == Some(&'\n') {
                characters.next();
            }
            character = '\n';
        }
        output.push(character);
    }
    Some(output)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn detects_cookie_and_normalizes_all_physical_line_endings() {
        let raw = b"#!/usr/bin/python\r\n# -*- coding: ISO8859_1 -*-\rliteral = 'caf\xe9'\n";
        let source = PythonSource::decode(raw, 100).unwrap();
        assert_eq!(
            source.text,
            "#!/usr/bin/python\n# -*- coding: ISO8859_1 -*-\nliteral = 'café'\n"
        );
        let start = source.text.find("café").unwrap();
        let ranges = source
            .original_ranges(&[start..start + "café".len(), 0..source.text.len()])
            .unwrap();
        assert_eq!(&raw[ranges[0].clone()], b"caf\xe9");
        assert_eq!(ranges[1], 0..raw.len());
        assert!(source.original_ranges(&[start + 4..start + 5]).is_none());
    }

    #[test]
    fn preserves_bom_and_utf8_byte_coordinates() {
        let raw = b"\xef\xbb\xbf# coding: utf_8_sig\r\nname = 'caf\xc3\xa9'\r";
        let source = PythonSource::decode(raw, 100).unwrap();
        let start = source.text.find("café").unwrap();
        let ranges = source.original_ranges(&[start..start + 5, 0..1]).unwrap();
        assert_eq!(&raw[ranges[0].clone()], b"caf\xc3\xa9");
        assert_eq!(ranges[1], 3..4);
    }

    #[test]
    fn fails_closed_on_unsupported_conflicting_invalid_and_oversized_decodes() {
        for raw in [
            b"# coding: cp1252\nname=1\n".as_slice(),
            b"\xef\xbb\xbf# coding: latin-1\nname=1\n",
            b"\xef\xbb\xbf# coding: utf8\nname=1\n",
            b"# coding: ascii\nname='\xe9'\n",
            b"name=1\n# coding: latin-1\nname='\xe9'\n",
            b"\n\n# coding: latin-1\nname='\xe9'\n",
            b"name='\xe9'\n",
        ] {
            assert!(PythonSource::decode(raw, 100).is_none(), "{raw:?}");
        }
        let expands = b"# coding: latin-1\nname='\xe9'\n";
        assert!(PythonSource::decode(expands, expands.len()).is_none());
        assert!(PythonSource::decode(b"# coding: US-ASCII\nname=1\n", 100).is_some());
    }
}
