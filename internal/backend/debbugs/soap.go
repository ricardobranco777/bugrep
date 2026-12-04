// SPDX-License-Identifier: BSD-2-Clause
// SPDX-FileCopyrightText: 2026 Rafael Passos <rafael@rcpassos.me>
// SPDX-FileCopyrightText: 2026 Ricardo Branco

package debbugs

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"strconv"
	"strings"
	"time"
)

// This file implements just enough of the Debbugs SOAP 1.1 interface
// (cgi-bin/soap.cgi) for bugrep: envelope building, namespace-agnostic
// response parsing, and Fault extraction. Responses are parsed into a
// minimal DOM so that SOAP::Lite's generated container names (s-gensym3
// and friends) and namespace prefixes never need to be hardcoded.

// xmlNode is a minimal namespace-agnostic DOM node. Name is the local
// element name; Text is the concatenation of the character data directly
// inside the element; Attrs maps local attribute names to values.
type xmlNode struct {
	Name     string
	Text     string
	Attrs    map[string]string
	Children []*xmlNode
}

// parseXML parses a whole XML document into the xmlNode tree.
func parseXML(data []byte) (*xmlNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var root *xmlNode
	var stack []*xmlNode
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xmlNode{Name: t.Name.Local}
			for _, a := range t.Attr {
				if n.Attrs == nil {
					n.Attrs = make(map[string]string)
				}
				n.Attrs[a.Name.Local] = a.Value
			}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("XML document has multiple root elements")
				}
				root = n
			} else {
				top := stack[len(stack)-1]
				top.Children = append(top.Children, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].Text += string(t)
			}
		}
	}
	if root == nil {
		return nil, errors.New("empty XML document")
	}
	return root, nil
}

// child returns the first direct child element with the given local name,
// or nil.
func (n *xmlNode) child(name string) *xmlNode {
	for _, c := range n.Children {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// trimText returns the node's direct text, trimmed of surrounding
// whitespace.
func (n *xmlNode) trimText() string { return strings.TrimSpace(n.Text) }

// stringValue returns the node's text, decoding it when SOAP::Lite
// serialized the string as base64 (xsi:type="xsd:base64Binary"), which it
// does for values containing non-ASCII bytes, e.g. accented names in owner
// and originator fields.
func (n *xmlNode) stringValue() string {
	t := n.trimText()
	if typ := n.Attrs["type"]; strings.HasSuffix(typ, "base64Binary") || strings.HasSuffix(typ, "base64") {
		if b, err := base64.StdEncoding.DecodeString(t); err == nil {
			return strings.ToValidUTF8(string(b), "\uFFFD")
		}
	}
	return strings.ToValidUTF8(t, "\uFFFD")
}

// soapFault is a SOAP 1.1 Fault.
type soapFault struct {
	Code   string
	String string
	Detail string
}

func (f *soapFault) Error() string {
	msg := f.String
	if msg == "" {
		msg = f.Code
	}
	if f.Detail != "" {
		msg += ": " + f.Detail
	}
	return "SOAP fault " + f.Code + ": " + msg
}

// faultFromNode builds a soapFault from a <Fault> element.
func faultFromNode(f *xmlNode) *soapFault {
	fault := &soapFault{}
	if c := f.child("faultcode"); c != nil {
		fault.Code = c.trimText()
	}
	if c := f.child("faultstring"); c != nil {
		fault.String = c.trimText()
	}
	if c := f.child("detail"); c != nil {
		fault.Detail = c.trimText()
	}
	return fault
}

// envelopeBody parses a SOAP envelope and returns its Body element,
// converting a contained Fault into an error.
func envelopeBody(data []byte) (*xmlNode, error) {
	root, err := parseXML(data)
	if err != nil {
		return nil, fmt.Errorf("parsing SOAP response: %w", err)
	}
	if root.Name != "Envelope" {
		return nil, fmt.Errorf("SOAP response root is %q, not Envelope", root.Name)
	}
	body := root.child("Body")
	if body == nil {
		return nil, errors.New("SOAP response has no Body")
	}
	if f := body.child("Fault"); f != nil {
		return nil, faultFromNode(f)
	}
	return body, nil
}

// faultError returns the soapFault contained in data, or nil if data is
// not a SOAP Fault document. Used for non-2xx responses, since SOAP 1.1
// delivers faults with HTTP 500.
func faultError(data []byte) error {
	root, err := parseXML(data)
	if err != nil || root.Name != "Envelope" {
		return nil
	}
	body := root.child("Body")
	if body == nil {
		return nil
	}
	if f := body.child("Fault"); f != nil {
		return faultFromNode(f)
	}
	return nil
}

// methodResponse returns the <method>Response element of a SOAP envelope.
func methodResponse(data []byte, method string) (*xmlNode, error) {
	body, err := envelopeBody(data)
	if err != nil {
		return nil, err
	}
	resp := body.child(method + "Response")
	if resp == nil {
		return nil, fmt.Errorf("SOAP response has no %sResponse element", method)
	}
	return resp, nil
}

// soapKV is one key/value pair of a get_bugs call. Exactly one of Value
// (scalar string), Values (string array) or Ints (int array) is set,
// matching Debbugs::Bugs::get_bugs' SCALAR|ARRAYREF parameters: array
// values are ORed within a key, and keys are ANDed across the call.
type soapKV struct {
	Key    string
	Value  string
	Values []string
	Ints   []int
}

// soapArg is one positional SOAP call argument. A nil Array encodes a
// scalar of type Typ; a non-nil Array encodes a soapenc:Array of Typ.
type soapArg struct {
	Name  string
	Typ   string // "xsd:string" or "xsd:int"
	Value string
	Array []string
}

func argString(name, value string) soapArg {
	return soapArg{Name: name, Typ: "xsd:string", Value: value}
}

func argInt(name string, n int) soapArg {
	return soapArg{Name: name, Typ: "xsd:int", Value: strconv.Itoa(n)}
}

func argStrings(name string, items []string) soapArg {
	return soapArg{Name: name, Typ: "xsd:string", Array: items}
}

func argInts(name string, ints []int) soapArg {
	items := make([]string, len(ints))
	for i, n := range ints {
		items[i] = strconv.Itoa(n)
	}
	return soapArg{Name: name, Typ: "xsd:int", Array: items}
}

func escapeXML(sb *strings.Builder, s string) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return // xml.EscapeText only fails when the writer fails; bytes.Buffer never does
	}
	sb.Write(buf.Bytes())
}

func (a soapArg) writeTo(sb *strings.Builder) {
	sb.WriteString(`<`)
	sb.WriteString(a.Name)
	if a.Array != nil {
		sb.WriteString(` xsi:type="soapenc:Array" soapenc:arrayType="`)
		sb.WriteString(a.Typ)
		sb.WriteString(`[`)
		sb.WriteString(strconv.Itoa(len(a.Array)))
		sb.WriteString(`]">`)
		for _, item := range a.Array {
			sb.WriteString(`<item xsi:type="`)
			sb.WriteString(a.Typ)
			sb.WriteString(`">`)
			escapeXML(sb, item)
			sb.WriteString(`</item>`)
		}
	} else {
		sb.WriteString(` xsi:type="`)
		sb.WriteString(a.Typ)
		sb.WriteString(`">`)
		escapeXML(sb, a.Value)
	}
	sb.WriteString(`</`)
	sb.WriteString(a.Name)
	sb.WriteString(`>`)
}

// buildEnvelope serializes a SOAP 1.1 request envelope for method with the
// given arguments, in the shape Debbugs' SOAP::Lite server expects.
func buildEnvelope(method string, args []soapArg) string {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	sb.WriteString(`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"` +
		` xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/"` +
		` xmlns:xsd="http://www.w3.org/2001/XMLSchema"` +
		` xmlns:xsi="http://www.w3.org/1999/XMLSchema-instance">`)
	sb.WriteString(`<soap:Header/>`)
	sb.WriteString(`<soap:Body>`)
	sb.WriteString(`<`)
	sb.WriteString(method)
	sb.WriteString(` xmlns="Debbugs/SOAP">`)
	for _, a := range args {
		a.writeTo(&sb)
	}
	sb.WriteString(`</`)
	sb.WriteString(method)
	sb.WriteString(`>`)
	sb.WriteString(`</soap:Body></soap:Envelope>`)
	return sb.String()
}

// getBugsArgs encodes get_bugs key/value pairs as positional <arg0>,
// <arg1>, ... elements, matching Debbugs::SOAP::__collapse_params.
func getBugsArgs(pairs []soapKV) []soapArg {
	args := make([]soapArg, 0, 2*len(pairs))
	for i, kv := range pairs {
		args = append(args, argString(fmt.Sprintf("arg%d", 2*i), kv.Key))
		name := fmt.Sprintf("arg%d", 2*i+1)
		switch {
		case len(kv.Ints) > 0:
			args = append(args, argInts(name, kv.Ints))
		case len(kv.Values) > 0:
			args = append(args, argStrings(name, kv.Values))
		default:
			args = append(args, argString(name, kv.Value))
		}
	}
	return args
}

// parseIntArrayResponse parses a response whose payload is a soapenc:Array
// of integers (newest_bugs, get_bugs). An empty array (xsd:anyType[0])
// yields an empty slice.
func parseIntArrayResponse(data []byte, method string) ([]int, error) {
	resp, err := methodResponse(data, method)
	if err != nil {
		return nil, err
	}
	arr := resp.child("Array")
	if arr == nil {
		arr = resp
	}
	var ids []int
	for _, item := range arr.Children {
		if item.Name != "item" {
			continue
		}
		n, err := strconv.Atoi(item.trimText())
		if err != nil {
			continue
		}
		ids = append(ids, n)
	}
	return ids, nil
}

// bugReport is one bug's status record as returned by get_status
// (Debbugs::Status::get_bug_status, with the SOAP layer's key names).
type bugReport struct {
	BugNum     int
	Subject    string
	Severity   string
	Package    string
	Source     string
	Pending    string // "pending", "pending-fixed", "forwarded", "fixed", "done", "absent"
	Done       string // who marked it done; non-empty means closed
	Originator string
	Owner      string
	Tags       string // space-separated
	Summary    string
	Forwarded  string
	Affects    string
	Blocks     string
	BlockedBy  string
	MergedWith string
	Archived   string // "0" or "1"

	Date         int64 // creation epoch
	LastModified int64
	LogModified  int64

	FoundVersions []string
	FixedVersions []string
}

// parseBugReport maps a get_status <value> element onto a bugReport.
// Unknown elements are ignored.
func parseBugReport(value *xmlNode) bugReport {
	var r bugReport
	for _, c := range value.Children {
		switch c.Name {
		case "bug_num":
			r.BugNum, _ = strconv.Atoi(c.trimText())
		case "subject":
			r.Subject = c.stringValue()
		case "severity":
			r.Severity = c.stringValue()
		case "package":
			r.Package = c.stringValue()
		case "source":
			r.Source = c.stringValue()
		case "pending":
			r.Pending = c.stringValue()
		case "done":
			r.Done = c.stringValue()
		case "originator":
			r.Originator = c.stringValue()
		case "owner":
			r.Owner = c.stringValue()
		case "tags":
			r.Tags = c.stringValue()
		case "summary":
			r.Summary = c.stringValue()
		case "forwarded":
			r.Forwarded = c.stringValue()
		case "affects":
			r.Affects = c.stringValue()
		case "blocks":
			r.Blocks = c.stringValue()
		case "blockedby":
			r.BlockedBy = c.stringValue()
		case "mergedwith":
			r.MergedWith = c.stringValue()
		case "archived":
			r.Archived = c.stringValue()
		case "date":
			r.Date, _ = strconv.ParseInt(c.trimText(), 10, 64)
		case "last_modified":
			r.LastModified, _ = strconv.ParseInt(c.trimText(), 10, 64)
		case "log_modified":
			r.LogModified, _ = strconv.ParseInt(c.trimText(), 10, 64)
		case "found_versions":
			r.FoundVersions = itemTexts(c)
		case "fixed_versions":
			r.FixedVersions = itemTexts(c)
		}
	}
	return r
}

// itemTexts collects the text of the <item> children of an element.
func itemTexts(n *xmlNode) []string {
	var out []string
	for _, c := range n.Children {
		if c.Name == "item" {
			out = append(out, c.stringValue())
		}
	}
	return out
}

// parseStatusResponse parses a get_status response: a hash of bug number
// to bug record, serialized by SOAP::Lite as one container element (named
// e.g. <s-gensym3> or <apacheref>) of <item><key/><value/></item> entries.
// The container name is deliberately not hardcoded, since SOAP::Lite's
// gensym counter varies.
func parseStatusResponse(data []byte) (map[int]bugReport, error) {
	resp, err := methodResponse(data, "get_status")
	if err != nil {
		return nil, err
	}
	container := resp
	if resp.child("item") == nil && len(resp.Children) > 0 {
		container = resp.Children[0]
	}
	out := make(map[int]bugReport)
	for _, item := range container.Children {
		if item.Name != "item" {
			continue
		}
		keyNode, valNode := item.child("key"), item.child("value")
		if keyNode == nil || valNode == nil {
			continue
		}
		id, err := strconv.Atoi(keyNode.trimText())
		if err != nil {
			continue
		}
		r := parseBugReport(valNode)
		if r.BugNum == 0 {
			r.BugNum = id
		}
		out[id] = r
	}
	return out, nil
}

// bugLogMessage is one message of a bug's log as returned by get_bug_log.
// Attachments and the rendered HTML are ignored.
type bugLogMessage struct {
	MsgNum int
	Header string
	Body   string
}

// parseBugLogResponse parses a get_bug_log response: a soapenc:Array of
// items with msg_num, header and body (plus attachments/html, which
// Debbugs::SOAP includes and we ignore).
func parseBugLogResponse(data []byte) ([]bugLogMessage, error) {
	resp, err := methodResponse(data, "get_bug_log")
	if err != nil {
		return nil, err
	}
	arr := resp.child("Array")
	if arr == nil {
		arr = resp
	}
	var msgs []bugLogMessage
	for _, item := range arr.Children {
		if item.Name != "item" {
			continue
		}
		var m bugLogMessage
		if c := item.child("msg_num"); c != nil {
			m.MsgNum, _ = strconv.Atoi(c.trimText())
		}
		if c := item.child("header"); c != nil {
			m.Header = c.stringValue()
		}
		if c := item.child("body"); c != nil {
			m.Body = c.stringValue()
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

// parseMessageMeta extracts the author and date from a bug log message's
// RFC 5322 header block, decoding RFC 2047 MIME-words. Malformed legacy
// headers degrade to a line-by-line scan instead of failing.
func parseMessageMeta(header string) (from string, created time.Time) {
	dec := new(mime.WordDecoder)
	if msg, err := mail.ReadMessage(strings.NewReader(header + "\r\n\r\n")); err == nil {
		from = msg.Header.Get("From")
		if f, err := dec.DecodeHeader(from); err == nil {
			from = f
		}
		if d, err := mail.ParseDate(msg.Header.Get("Date")); err == nil {
			created = d
		}
		return from, created
	}
	for _, line := range strings.Split(header, "\n") {
		// Continuation lines belong to the previous header; the ones we
		// care about start at column 0.
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "From:"); ok && from == "" {
			from = strings.TrimSpace(v)
			if f, err := dec.DecodeHeader(from); err == nil {
				from = f
			}
		}
		if v, ok := strings.CutPrefix(line, "Date:"); ok && created.IsZero() {
			if d, err := mail.ParseDate(strings.TrimSpace(v)); err == nil {
				created = d
			}
		}
	}
	return from, created
}
