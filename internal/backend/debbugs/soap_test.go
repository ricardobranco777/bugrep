// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"strings"
	"testing"
	"time"
)

func TestBuildEnvelopeNewestBugs(t *testing.T) {
	env := buildEnvelope("newest_bugs", []soapArg{argInt("amount", 10)})
	for _, want := range []string{
		`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"`,
		`<soap:Header/>`,
		`<soap:Body>`,
		`<newest_bugs xmlns="Debbugs/SOAP">`,
		`<amount xsi:type="xsd:int">10</amount>`,
		`</newest_bugs>`,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("envelope missing %q:\n%s", want, env)
		}
	}
}

func TestBuildEnvelopeEscapesValues(t *testing.T) {
	env := buildEnvelope("get_bugs", getBugsArgs([]soapKV{{Key: "owner", Value: "a&b<c>@example.org"}}))
	if !strings.Contains(env, `<arg1 xsi:type="xsd:string">a&amp;b&lt;c&gt;@example.org</arg1>`) {
		t.Errorf("value not escaped:\n%s", env)
	}
}

func TestGetBugsArgs(t *testing.T) {
	args := getBugsArgs([]soapKV{
		{Key: "package", Value: "apt"},
		{Key: "status", Values: []string{"open", "forwarded"}},
		{Key: "bugs", Ints: []int{1, 2}},
	})
	if len(args) != 6 {
		t.Fatalf("expected 6 args, got %d", len(args))
	}
	if args[0].Name != "arg0" || args[0].Value != "package" {
		t.Errorf("arg0: %+v", args[0])
	}
	if args[1].Name != "arg1" || args[1].Value != "apt" || args[1].Array != nil {
		t.Errorf("arg1: %+v", args[1])
	}
	if args[3].Name != "arg3" || len(args[3].Array) != 2 || args[3].Typ != "xsd:string" {
		t.Errorf("arg3: %+v", args[3])
	}
	if args[5].Name != "arg5" || len(args[5].Array) != 2 || args[5].Typ != "xsd:int" || args[5].Array[1] != "2" {
		t.Errorf("arg5: %+v", args[5])
	}

	env := buildEnvelope("get_bugs", args)
	for _, want := range []string{
		`<arg3 xsi:type="soapenc:Array" soapenc:arrayType="xsd:string[2]">`,
		`<item xsi:type="xsd:string">open</item>`,
		`<arg5 xsi:type="soapenc:Array" soapenc:arrayType="xsd:int[2]">`,
		`<item xsi:type="xsd:int">2</item>`,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("envelope missing %q:\n%s", want, env)
		}
	}
}

func TestParseNewestBugsResponse(t *testing.T) {
	data := `<?xml version="1.0" encoding="UTF-8"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance"><soap:Body><newest_bugsResponse xmlns="Debbugs/SOAP"><soapenc:Array soapenc:arrayType="xsd:int[3]" xsi:type="soapenc:Array"><item xsi:type="xsd:int">66320</item><item xsi:type="xsd:int">66321</item><item xsi:type="xsd:int">66322</item></soapenc:Array></newest_bugsResponse></soap:Body></soap:Envelope>`
	ids, err := parseIntArrayResponse([]byte(data), "newest_bugs")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[0] != 66320 || ids[2] != 66322 {
		t.Errorf("got %v", ids)
	}
}

func TestParseIntArrayEmpty(t *testing.T) {
	data := `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance"><soap:Body><get_bugsResponse xmlns="Debbugs/SOAP"><soapenc:Array soapenc:arrayType="xsd:anyType[0]" xsi:type="soapenc:Array"/></get_bugsResponse></soap:Body></soap:Envelope>`
	ids, err := parseIntArrayResponse([]byte(data), "get_bugs")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Errorf("expected no ids, got %v", ids)
	}
}

const statusValueXML = `
<value>
  <bug_num>810629</bug_num>
  <subject>test bug &amp; more</subject>
  <severity>important</severity>
  <package>test-package</package>
  <source>test-source</source>
  <pending>pending-fixed</pending>
  <tags>patch security</tags>
  <summary>a summary</summary>
  <originator>user@example.org</originator>
  <owner>owner@example.org</owner>
  <forwarded>https://example.org/bug/1</forwarded>
  <mergedwith>789 101112</mergedwith>
  <blockedby>456</blockedby>
  <blocks>789</blocks>
  <affects>other-package</affects>
  <archived>1</archived>
  <date>1234567890</date>
  <last_modified>1234567900</last_modified>
  <log_modified>1234567950</log_modified>
  <found_versions><item>1.0</item><item>1.1</item></found_versions>
  <fixed_versions><item>1.2</item></fixed_versions>
</value>`

func TestParseStatusResponseGensym(t *testing.T) {
	for _, container := range []string{"s-gensym3", "s-gensym1", "apacheref"} {
		data := `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><get_statusResponse xmlns="Debbugs/SOAP"><` +
			container + `><item><key>810629</key>` + statusValueXML + `</item></` + container + `>` +
			`</get_statusResponse></soap:Body></soap:Envelope>`
		m, err := parseStatusResponse([]byte(data))
		if err != nil {
			t.Fatalf("%s: %v", container, err)
		}
		r, ok := m[810629]
		if !ok {
			t.Fatalf("%s: bug 810629 missing from %v", container, m)
		}
		if r.Subject != "test bug & more" || r.Severity != "important" || r.Package != "test-package" {
			t.Errorf("%s: %+v", container, r)
		}
		if r.Source != "test-source" || r.Pending != "pending-fixed" || r.Tags != "patch security" {
			t.Errorf("%s: %+v", container, r)
		}
		if r.Originator != "user@example.org" || r.Owner != "owner@example.org" {
			t.Errorf("%s: %+v", container, r)
		}
		if r.Date != 1234567890 || r.LastModified != 1234567900 || r.LogModified != 1234567950 {
			t.Errorf("%s: timestamps: %+v", container, r)
		}
		if r.MergedWith != "789 101112" || r.BlockedBy != "456" || r.Blocks != "789" || r.Archived != "1" {
			t.Errorf("%s: %+v", container, r)
		}
		if len(r.FoundVersions) != 2 || r.FoundVersions[1] != "1.1" {
			t.Errorf("%s: found_versions: %v", container, r.FoundVersions)
		}
		if len(r.FixedVersions) != 1 || r.FixedVersions[0] != "1.2" {
			t.Errorf("%s: fixed_versions: %v", container, r.FixedVersions)
		}
	}
}

func TestParseStatusResponseBase64(t *testing.T) {
	// SOAP::Lite serializes strings with non-ASCII bytes as base64Binary.
	data := `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance"><soap:Body><get_statusResponse xmlns="Debbugs/SOAP"><s-gensym3><item><key>1156161</key><value>` +
		`<bug_num>1156161</bug_num>` +
		`<owner xsi:type="xsd:base64Binary">THVrYXMgTcOkcmRpYW4gPGx1a2FzLm1hZXJkaWFuQG9zcy5xdWFsY29tbS5jb20+</owner>` +
		`<originator xsi:type="xsd:base64Binary">THVrYXMgTcOkcmRpYW4gPGx1a2FzLm1hZXJkaWFuQG9zcy5xdWFsY29tbS5jb20+</originator>` +
		`<subject xsi:type="xsd:string">plain ASCII subject</subject>` +
		`</value></item></s-gensym3></get_statusResponse></soap:Body></soap:Envelope>`
	m, err := parseStatusResponse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	r := m[1156161]
	if r.Owner != "Lukas Märdian <lukas.maerdian@oss.qualcomm.com>" {
		t.Errorf("owner: %q", r.Owner)
	}
	if r.Originator != "Lukas Märdian <lukas.maerdian@oss.qualcomm.com>" {
		t.Errorf("originator: %q", r.Originator)
	}
	if r.Subject != "plain ASCII subject" {
		t.Errorf("subject: %q", r.Subject)
	}
}

func TestParseStatusResponseEmpty(t *testing.T) {
	data := `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><get_statusResponse xmlns="Debbugs/SOAP"><s-gensym3 xsi:nil="true"/></get_statusResponse></soap:Body></soap:Envelope>`
	m, err := parseStatusResponse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 0 {
		t.Errorf("expected empty map, got %v", m)
	}
}

func TestParseStatusResponseFault(t *testing.T) {
	data := `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><soap:Fault><faultcode>Client</faultcode><faultstring>Invalid request</faultstring><detail>Need at least 1 key to search by</detail></soap:Fault></soap:Body></soap:Envelope>`
	_, err := parseStatusResponse([]byte(data))
	if err == nil {
		t.Fatal("expected fault error")
	}
	var fault *soapFault
	if !strings.Contains(err.Error(), "Invalid request") || !strings.Contains(err.Error(), "Need at least 1 key") {
		t.Errorf("unexpected error: %v", err)
	}
	if f, ok := faultError([]byte(data)).(*soapFault); !ok || f.Code != "Client" {
		t.Errorf("faultError: %v (as %T = %v)", fault, f, f)
	}
}

func TestFaultErrorNonSOAP(t *testing.T) {
	if err := faultError([]byte(`<html><title>503 Service Unavailable</title></html>`)); err != nil {
		t.Errorf("expected nil for non-SOAP body, got %v", err)
	}
}

func TestHTMLErrorMessage(t *testing.T) {
	if got := htmlErrorMessage([]byte(`<html><head><title>504 Gateway Time-out</title></head><body>...</body></html>`)); got != "504 Gateway Time-out" {
		t.Errorf("got %q", got)
	}
	if got := htmlErrorMessage([]byte(`plain error`)); got != "plain error" {
		t.Errorf("got %q", got)
	}
	if got := htmlErrorMessage([]byte(`<html><body>no title</body></html>`)); got != "HTML error page" {
		t.Errorf("got %q", got)
	}
	// Multi-byte UTF-8 rune spanning byte 200 must not be split mid-rune.
	longUTF8 := strings.Repeat("a", 199) + "ä" + strings.Repeat("b", 20)
	if got := htmlErrorMessage([]byte(longUTF8)); got != strings.Repeat("a", 199)+"..." {
		t.Errorf("utf8 truncation: got %q", got)
	}
}

func TestParseBugLogResponse(t *testing.T) {
	data := `<?xml version="1.0"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance">
  <soap:Body>
    <get_bug_logResponse xmlns="Debbugs/SOAP">
      <soapenc:Array soapenc:arrayType="xsd:ur-type[2]" xsi:type="soapenc:Array">
        <item>
          <header>From: alice@example.org&#10;Subject: Test bug</header>
          <body>First message body.</body>
          <attachments xsi:type="soapenc:Array" soapenc:arrayType="xsd:anyType[0]"/>
          <html>&lt;p&gt;rendered&lt;/p&gt;</html>
          <msg_num xsi:type="xsd:int">1</msg_num>
        </item>
        <item>
          <header>From: bob@example.org&#10;Subject: Re: Test bug</header>
          <body>Second message body.</body>
          <msg_num xsi:type="xsd:int">2</msg_num>
        </item>
      </soapenc:Array>
    </get_bug_logResponse>
  </soap:Body>
</soap:Envelope>`
	msgs, err := parseBugLogResponse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	if msgs[0].MsgNum != 1 || !strings.Contains(msgs[0].Body, "First message") {
		t.Errorf("msg 0: %+v", msgs[0])
	}
	if msgs[1].MsgNum != 2 || !strings.Contains(msgs[1].Header, "bob@example.org") {
		t.Errorf("msg 1: %+v", msgs[1])
	}
}

func TestParseMessageMeta(t *testing.T) {
	header := "From: =?UTF-8?q?J=C3=BCrgen_M=C3=BCller?= <jm@example.org>\r\nDate: Mon, 02 Jan 2006 15:04:05 -0700\r\nSubject: hi"
	from, date := parseMessageMeta(header)
	if from != "Jürgen Müller <jm@example.org>" {
		t.Errorf("from: %q", from)
	}
	want := time.Date(2006, 1, 2, 15, 4, 5, 0, time.FixedZone("", -7*3600))
	if !date.Equal(want) {
		t.Errorf("date: %v, want %v", date, want)
	}
}

func TestParseMessageMetaMalformed(t *testing.T) {
	// A header block that net/mail rejects (a continuation line first)
	// falls back to the line scan.
	header := " stray continuation\nFrom: bob@example.org\nDate: Mon, 02 Jan 2006 15:04:05 +0000"
	from, date := parseMessageMeta(header)
	if from != "bob@example.org" {
		t.Errorf("from: %q", from)
	}
	if date.IsZero() {
		t.Error("date not parsed")
	}
}

func TestParseMessageMetaEmpty(t *testing.T) {
	from, date := parseMessageMeta("")
	if from != "" || !date.IsZero() {
		t.Errorf("got %q %v", from, date)
	}
}
