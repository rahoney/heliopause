// Package sourcewire frames source input and decodes canonical scanner reports.
package sourcewire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

const (
	Schema          = "helox.source-scan/v3"
	MessageLimit    = 1 << 20
	MemberPathLimit = 4096
	FindingLimit    = 32
)

type Status uint8

const (
	Complete Status = iota
	ParseIncomplete
	ParserUnavailable
	UnsupportedLanguage
	OutputIncomplete
	EncodingIncomplete
)

type Finding struct {
	Rule  string `json:"rule"`
	Bytes struct {
		Start int `json:"start"`
		End   int `json:"end"`
	} `json:"bytes"`
}

// RuleLocation describes the verified first match for the single-rule v1
// profiles. These patterns request manual review with medium severity.
func RuleLocation(rule, path string, start, end int) string {
	return fmt.Sprintf("Rule %s v1 (medium), first at member path SHA-256 %x, bytes %d to %d.", rule, sha256.Sum256([]byte(path)), start, end)
}

type Result struct {
	Key      string    `json:"key"`
	Status   Status    `json:"status"`
	Findings []Finding `json:"findings"`
}

type Report struct {
	Schema  string   `json:"schema"`
	Profile string   `json:"profile"`
	Run     string   `json:"run"`
	Members []Result `json:"members"`
}

func WriteFrame(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(body) == 0 || len(body) > MessageLimit {
		return errors.New("source scanner metadata frame exceeds its bound")
	}
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(body)))
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// MemberKey binds a report row to the run, exact artifact and member bytes.
// The framed identifiers cannot contain NUL.
func MemberKey(run, subject, member, language, digest string) string {
	hash := sha256.New()
	_, _ = fmt.Fprint(hash, "helox.source-member/v3\x00", run, "\x00", subject, "\x00", member, "\x00", language, "\x00", digest)
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// DecodeReport checks the fixed envelope and canonical representation. The
// caller still owns verification of exact member keys, status and rule ranges.
func DecodeReport(body []byte, profile, run string, memberCount int) (Report, error) {
	var report Report
	if len(body) == 0 || len(body) > MessageLimit || !utf8.Valid(body) || json.Unmarshal(body, &report) != nil ||
		report.Schema != Schema || report.Profile != profile || report.Run != run || len(report.Members) != memberCount {
		return Report{}, errors.New("source scanner report does not match the request")
	}
	// Compact ordered JSON excludes unknown, duplicate and differently cased fields.
	if canonical, err := json.Marshal(report); err != nil || !bytes.Equal(body, canonical) {
		return Report{}, errors.New("source scanner report is not canonical")
	}
	return report, nil
}

// ValidUTF8Result checks the rule, status and measured ranges for a UTF-8 member.
func ValidUTF8Result(row Result, body []byte, rule string) bool {
	if row.Findings == nil || len(row.Findings) > FindingLimit {
		return false
	}
	switch row.Status {
	case Complete:
	case OutputIncomplete:
		if len(row.Findings) != FindingLimit {
			return false
		}
	case ParseIncomplete, ParserUnavailable, UnsupportedLanguage, EncodingIncomplete:
		return len(row.Findings) == 0
	default:
		return false
	}
	previous := -1
	for _, finding := range row.Findings {
		start, end := finding.Bytes.Start, finding.Bytes.End
		if finding.Rule != rule || start <= previous || end <= start || end > len(body) ||
			!utf8.RuneStart(body[start]) || (end < len(body) && !utf8.RuneStart(body[end])) {
			return false
		}
		previous = start
	}
	return true
}
