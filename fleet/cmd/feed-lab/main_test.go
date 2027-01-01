//go:build fleet_feed_lab

package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

const (
	labTestOwner = "a1111111-1111-4111-8111-111111111111"
	labTestTgt   = "22222222-2222-4222-8222-222222222222"
	labTestSub   = "33333333-3333-4333-8333-333333333333"
	labTestProbe = "synthetic-probe-segment"
)

func labTestKey(base byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = base + byte(i)
	}
	return k
}

func labTestInput() labInput {
	return labInput{
		OwnerID:        labTestOwner,
		TargetID:       labTestTgt,
		SubscriptionID: labTestSub,
		Key:            labTestKey(1),
		SealKey:        labTestKey(100),
		Probe:          labTestProbe,
		Now:            time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Base64:         false,
	}
}

func labTestLine(t *testing.T, in labInput) string {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal("marshal")
	}
	return string(b) + "\n"
}

func labRead(s string) (labInput, error) {
	return readInput(bufio.NewReader(strings.NewReader(s)))
}

// labSensitive lists values that must never appear in diagnostics.
func labSensitive(in labInput) []string {
	return []string{
		in.OwnerID, in.TargetID, in.SubscriptionID, in.Probe,
		base64.StdEncoding.EncodeToString(in.Key),
		base64.StdEncoding.EncodeToString(in.SealKey),
	}
}

func TestFeedLabReadInputValid(t *testing.T) {
	for _, b64 := range []bool{false, true} {
		want := labTestInput()
		want.Base64 = b64
		line := labTestLine(t, want)
		got, err := labRead(line)
		if err != nil {
			t.Fatalf("base64=%v: valid input refused", b64)
		}
		if got.OwnerID != want.OwnerID || got.TargetID != want.TargetID || got.SubscriptionID != want.SubscriptionID ||
			!bytes.Equal(got.Key, want.Key) || !bytes.Equal(got.SealKey, want.SealKey) ||
			got.Probe != want.Probe || !got.Now.Equal(want.Now) || got.Base64 != b64 {
			t.Fatalf("base64=%v: decoded value mismatch", b64)
		}
	}
}

func TestFeedLabReadInputSmallBuffer(t *testing.T) {
	want := labTestInput()
	line := labTestLine(t, want)
	got, err := readInput(bufio.NewReaderSize(strings.NewReader(line), 16))
	if err != nil || !got.Now.Equal(want.Now) || got.Probe != want.Probe {
		t.Fatal("valid input with small buffer refused or mismatched")
	}
}

func TestFeedLabReadInputFieldOrderPinned(t *testing.T) {
	line := labTestLine(t, labTestInput())
	order := []string{`"OwnerID"`, `"TargetID"`, `"SubscriptionID"`, `"Key"`, `"SealKey"`, `"Probe"`, `"Now"`, `"Base64"`}
	last := -1
	for _, name := range order {
		i := strings.Index(line, name)
		if i <= last {
			t.Fatalf("field %s out of order", name)
		}
		last = i
	}
	if !strings.HasPrefix(line, `{"OwnerID":`) || !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
		t.Fatal("packet is not one compact line")
	}
	// Any reordering must be refused (exact json.Marshal form only).
	in := labTestInput()
	reordered := fmt.Sprintf(`{"TargetID":%q,"OwnerID":%q,"SubscriptionID":%q,"Key":%q,"SealKey":%q,"Probe":%q,"Now":%q,"Base64":false}`+"\n",
		in.TargetID, in.OwnerID, in.SubscriptionID,
		base64.StdEncoding.EncodeToString(in.Key), base64.StdEncoding.EncodeToString(in.SealKey),
		in.Probe, in.Now.Format(time.RFC3339Nano))
	if _, err := labRead(reordered); err == nil {
		t.Fatal("reordered fields accepted")
	}
}

func TestFeedLabReadInputInvalid(t *testing.T) {
	base := labTestInput()
	line := labTestLine(t, base)
	body := strings.TrimSuffix(line, "\n")

	mod := func(f func(*labInput)) string {
		in := labTestInput()
		f(&in)
		return labTestLine(t, in)
	}
	repl := func(old, new string) string {
		if !strings.Contains(body, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(body, old, new, 1) + "\n"
	}
	keyB64 := base64.StdEncoding.EncodeToString(base.Key)
	zeroKey := make([]byte, 32)
	if strings.ToUpper(labTestOwner) == labTestOwner {
		t.Fatal("uppercase owner mutation does not differ")
	}

	cases := []struct {
		name string
		in   string
	}{
		// framing
		{"empty", ""},
		{"only newline", "\n"},
		{"eof before newline", body},
		{"crlf", body + "\r\n"},
		{"trailing space", body + " \n"},
		{"leading space", " " + line},
		{"extra data on line", body + "x\n"},
		{"second json value", body + "{}\n"},
		{"two packets without newline", body + body + "\n"},
		{"no newline garbage", "not json"},
		{"malformed", "{\n"},
		{"not object", "[]\n"},
		{"null", "null\n"},
		{"oversize no newline", strings.Repeat("a", 20000)},
		{"oversize with newline", strings.Repeat("a", 20000) + "\n"},
		{"oversize probe", mod(func(in *labInput) { in.Probe = strings.Repeat("p", 8192) })},
		// schema strictness
		{"unknown field", repl(`"Base64":false}`, `"Base64":false,"Extra":1}`)},
		{"duplicate field", repl(`"Base64":false}`, `"Base64":false,"Base64":false}`)},
		{"case alias", repl(`"Probe"`, `"probe"`)},
		{"case alias upper", repl(`"OwnerID"`, `"OWNERID"`)},
		{"whitespace after colon", repl(`"Base64":false`, `"Base64": false`)},
		{"whitespace after comma", repl(`,"Probe"`, `, "Probe"`)},
		{"missing owner", repl(`"OwnerID":"`+base.OwnerID+`",`, ``)},
		{"missing key", repl(`"Key":"`+keyB64+`",`, ``)},
		{"missing base64", repl(`,"Base64":false`, ``)},
		{"missing now", strings.Replace(body, `"Now":"`+base.Now.Format(time.RFC3339Nano)+`",`, ``, 1) + "\n"},
		{"null key", repl(`"Key":"`+keyB64+`"`, `"Key":null`)},
		{"wrong type base64", repl(`"Base64":false`, `"Base64":"false"`)},
		{"wrong type probe", repl(`"Probe":"`+base.Probe+`"`, `"Probe":1`)},
		{"key not base64", repl(`"Key":"`+keyB64+`"`, `"Key":"!!!!"`)},
		// ids
		{"empty owner", mod(func(in *labInput) { in.OwnerID = "" })},
		{"empty target", mod(func(in *labInput) { in.TargetID = "" })},
		{"empty subscription", mod(func(in *labInput) { in.SubscriptionID = "" })},
		{"non uuid owner", mod(func(in *labInput) { in.OwnerID = "not-a-uuid" })},
		{"uppercase owner", mod(func(in *labInput) { in.OwnerID = strings.ToUpper(labTestOwner) })},
		{"braced owner", mod(func(in *labInput) { in.OwnerID = "{" + labTestOwner + "}" })},
		{"urn owner", mod(func(in *labInput) { in.OwnerID = "urn:uuid:" + labTestOwner })},
		{"hyphenless owner", mod(func(in *labInput) { in.OwnerID = strings.ReplaceAll(labTestOwner, "-", "") })},
		{"padded target", mod(func(in *labInput) { in.TargetID = " " + labTestTgt })},
		{"short subscription", mod(func(in *labInput) { in.SubscriptionID = labTestSub[:35] })},
		{"long subscription", mod(func(in *labInput) { in.SubscriptionID = labTestSub + "0" })},
		{"owner equals target", mod(func(in *labInput) { in.TargetID = in.OwnerID })},
		{"owner equals subscription", mod(func(in *labInput) { in.SubscriptionID = in.OwnerID })},
		{"target equals subscription", mod(func(in *labInput) { in.SubscriptionID = in.TargetID })},
		// keys
		{"nil key", mod(func(in *labInput) { in.Key = nil })},
		{"empty key", mod(func(in *labInput) { in.Key = []byte{} })},
		{"short key", mod(func(in *labInput) { in.Key = in.Key[:31] })},
		{"long key", mod(func(in *labInput) { in.Key = append(in.Key, 1) })},
		{"nil seal key", mod(func(in *labInput) { in.SealKey = nil })},
		{"short seal key", mod(func(in *labInput) { in.SealKey = in.SealKey[:31] })},
		{"long seal key", mod(func(in *labInput) { in.SealKey = append(in.SealKey, 1) })},
		{"zero key", mod(func(in *labInput) { in.Key = zeroKey })},
		{"zero seal key", mod(func(in *labInput) { in.SealKey = zeroKey })},
		{"identical keys", mod(func(in *labInput) { in.SealKey = append([]byte(nil), in.Key...) })},
		// time
		{"zero time", mod(func(in *labInput) { in.Now = time.Time{} })},
		{"unix epoch", mod(func(in *labInput) { in.Now = time.Unix(0, 0).UTC() })},
		{"non utc offset", mod(func(in *labInput) {
			in.Now = time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("x", 3600))
		})},
		{"time string garbage", repl(`"Now":"`+base.Now.Format(time.RFC3339Nano)+`"`, `"Now":"yesterday"`)},
		{"time number", repl(`"Now":"`+base.Now.Format(time.RFC3339Nano)+`"`, `"Now":1`)},
		// probe
		{"empty probe", mod(func(in *labInput) { in.Probe = "" })},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := labRead(tc.in)
			if err == nil {
				t.Fatal("invalid input accepted")
			}
			labAssertNoLeak(t, err.Error(), base)
		})
	}
}

func TestFeedLabReadInputLengthBoundary(t *testing.T) {
	// Total line including newline: exactly 8192 accepted, 8193 refused.
	in := labTestInput()
	in.Probe = "p"
	n := len(labTestLine(t, in))
	in.Probe = strings.Repeat("p", 8192-n+1)
	exact := labTestLine(t, in)
	if len(exact) != 8192 {
		t.Fatalf("fixture length %d", len(exact))
	}
	if _, err := labRead(exact); err != nil {
		t.Fatal("8192-byte line refused")
	}
	in.Probe += "p"
	over := labTestLine(t, in)
	if len(over) != 8193 {
		t.Fatalf("fixture length %d", len(over))
	}
	if _, err := labRead(over); err == nil {
		t.Fatal("8193-byte line accepted")
	}
}

func TestFeedLabReadInputNoReadAhead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	line := labTestLine(t, labTestInput())
	go func() { _, _ = pw.Write([]byte(line)) }() // stdin stays open afterwards

	type res struct {
		in  labInput
		err error
	}
	ch := make(chan res, 1)
	go func() {
		in, err := readInput(bufio.NewReader(pr))
		ch <- res{in, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil || r.in.Probe != labTestProbe {
			t.Fatal("readInput failed on open pipe")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readInput blocked after newline")
	}
}

func TestFeedLabReadInputLeavesFollowingBytes(t *testing.T) {
	// Only the first line is consumed; a following complete line stays
	// untouched in the reader, not silently merged.
	first := labTestLine(t, labTestInput())
	other := labTestInput()
	other.Probe = "synthetic-second-line"
	second := labTestLine(t, other)
	r := bufio.NewReader(strings.NewReader(first + second))
	got, err := readInput(r)
	if err != nil || got.Probe != labTestProbe {
		t.Fatal("first line refused or mismatched")
	}
	rest, err := io.ReadAll(r)
	if err != nil || string(rest) != second {
		t.Fatal("following line was consumed or altered")
	}
}

func labAssertNoLeak(t *testing.T, s string, in labInput) {
	t.Helper()
	for _, v := range labSensitive(in) {
		if v != "" && strings.Contains(s, v) {
			t.Fatal("diagnostic leaks a raw input value")
		}
	}
	if strings.Contains(s, "Now") && strings.Contains(s, "2027") {
		t.Fatal("diagnostic leaks time value")
	}
}

func TestFeedLabInputFormatterRedacted(t *testing.T) {
	in := labTestInput()
	if _, ok := any(in).(fmt.Formatter); !ok {
		t.Fatal("labInput value does not implement fmt.Formatter")
	}
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"}
	for _, v := range verbs {
		for _, arg := range []any{in, &in, []labInput{in}, map[string]labInput{"k": in}, struct{ I labInput }{in}} {
			out := fmt.Sprintf(v, arg)
			labAssertNoLeak(t, out, in)
			raw := fmt.Sprint(in.Key)
			if strings.Contains(out, raw) || strings.Contains(out, fmt.Sprint(in.SealKey)) {
				t.Fatalf("verb %s leaks key bytes", v)
			}
			if strings.Contains(out, fmt.Sprintf("%x", in.Key)) {
				t.Fatalf("verb %s leaks key hex", v)
			}
		}
	}
	labAssertNoLeak(t, fmt.Sprint(in), in)
	labAssertNoLeak(t, fmt.Sprintln(in), in)
}
