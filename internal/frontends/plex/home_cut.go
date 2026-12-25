package plex

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A stored Home is kept encoded: decoded it takes four times the memory. What must
// not be shown any more is cut out of it.

// homeCut says what becomes of a stored Home.
type homeCut struct {
	cards []string             // go, by their rating key
	rows  func(id string) bool // go, or are replaced by the one of that name in fresh
	fresh []encodedRow
}

// encodedRow is a row as it stands in an encoded Home.
type encodedRow struct {
	id  string
	raw []byte
}

var errHomeCut = errors.New("plex: a card to cut is not on the stored Home")

// homeCutter works through one stored Home.
type homeCutter struct {
	homeCut
	gone  map[string]bool // the cards; true once one was found
	used  map[string]bool // the names of rows that went or were replaced
	table map[string][]byte
}

func (c *homeCutter) card(ratingKey string) bool {
	if _, goes := c.gone[ratingKey]; !goes || ratingKey == "" {
		return false
	}
	c.gone[ratingKey] = true
	return true
}

// row returns what stands in place of the row id, and whether anything does.
func (c *homeCutter) row(id string) (raw []byte, instead bool) {
	if c.rows == nil || !c.rows(id) {
		return nil, false
	}
	c.used[id] = true
	return c.table[id], true
}

// cutHome returns body without the rows and cards that go, or nil when no row is
// left. A row without cards goes too. went has the rows that are not as they were.
func cutHome(body []byte, format model.Format, cut homeCut) (out []byte, went map[string]bool, err error) {
	c := &homeCutter{homeCut: cut, gone: map[string]bool{}, used: map[string]bool{}, table: map[string][]byte{}}
	for _, card := range cut.cards {
		c.gone[card] = false
	}
	for _, row := range cut.fresh {
		c.table[row.id] = row.raw
	}
	edit := c.xml
	if format == model.JSON {
		edit = c.json
	}
	if out, err = edit(body); err != nil {
		return nil, nil, err
	}
	for card, found := range c.gone {
		if !found {
			return nil, nil, fmt.Errorf("%w: %s", errHomeCut, card)
		}
	}
	return out, c.used, nil
}

// first returns the fresh rows that took no place. Only Continue Watching has one of
// its own, the first.
func (c *homeCutter) first() (raw [][]byte) {
	for _, row := range c.fresh {
		if !c.used[row.id] && (row.id == "home.continue" || strings.Contains(row.id, ".inprogress.")) {
			raw = append(raw, row.raw)
		}
	}
	return raw
}

// encodedRows returns the rows of an encoded Home.
func encodedRows(body []byte, format model.Format) (rows []encodedRow, err error) {
	if format == model.JSON {
		_, _, all, err := jsonPage(body)
		if errors.Is(err, errHomeCut) {
			return nil, nil // it has none
		}
		for _, raw := range all {
			members, err := jsonMembers(raw)
			if err != nil {
				return nil, err
			}
			rows = append(rows, encodedRow{jsonText(members, "hubIdentifier"), raw})
		}
		return rows, err
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	for depth := 0; ; {
		from := dec.InputOffset()
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		if e, ok := token.(xml.StartElement); ok {
			if depth++; depth == 1 {
				continue
			}
			depth--
			if err := dec.Skip(); err != nil {
				return nil, err
			}
			if e.Name.Local == "Hub" {
				rows = append(rows, encodedRow{xmlAttr(e, "hubIdentifier"), body[from:dec.InputOffset()]})
			}
		}
	}
}

type jsonMember struct {
	name  string
	value json.RawMessage
}

// jsonMembers keeps the order of the fields.
func jsonMembers(raw []byte) (members []jsonMember, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err = dec.Token(); err != nil {
		return nil, err
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil, err
		}
		m := jsonMember{}
		m.name, _ = name.(string)
		if err := dec.Decode(&m.value); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, nil
}

func jsonObject(members []jsonMember) []byte {
	out := []byte{'{'}
	for i, m := range members {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(append(strconv.AppendQuote(out, m.name), ':'), m.value...)
	}
	return append(out, '}')
}

func jsonArray(items []json.RawMessage) json.RawMessage {
	return append(append([]byte{'['}, bytes.Join(slices.Collect(func(yield func([]byte) bool) {
		for _, item := range items {
			if !yield(item) {
				return
			}
		}
	}), []byte{','})...), ']')
}

func jsonText(members []jsonMember, name string) (text string) {
	for _, m := range members {
		if m.name == name {
			_ = json.Unmarshal(m.value, &text)
		}
	}
	return text
}

// jsonPage takes an encoded page apart: the outermost object, its container, and
// the rows in it.
func jsonPage(body []byte) (root, page []jsonMember, rows []json.RawMessage, err error) {
	if root, err = jsonMembers(body); err != nil || len(root) != 1 {
		return nil, nil, nil, errors.Join(err, errHomeCut)
	}
	if page, err = jsonMembers(root[0].value); err != nil {
		return nil, nil, nil, err
	}
	at := slices.IndexFunc(page, func(m jsonMember) bool { return m.name == "Hub" })
	if at < 0 {
		return nil, nil, nil, errHomeCut
	}
	return root, page, rows, json.Unmarshal(page[at].value, &rows)
}

func (c *homeCutter) json(body []byte) ([]byte, error) {
	root, page, rows, err := jsonPage(body)
	if err != nil {
		return nil, err
	}
	var kept []json.RawMessage
	for _, row := range rows {
		if row, err = c.jsonRow(row); err != nil {
			return nil, err
		}
		if row != nil {
			kept = append(kept, row)
		}
	}
	for i, raw := range c.first() {
		kept = slices.Insert(kept, i, json.RawMessage(raw))
	}
	if len(kept) == 0 {
		return nil, nil
	}
	page[slices.IndexFunc(page, func(m jsonMember) bool { return m.name == "Hub" })].value = jsonArray(kept)
	lowerCounts(page, len(rows)-len(kept), len(kept))
	root[0].value = jsonObject(page)
	return append(jsonObject(root), '\n'), nil
}

func (c *homeCutter) jsonRow(raw json.RawMessage) (json.RawMessage, error) {
	row, err := jsonMembers(raw)
	if err != nil {
		return nil, err
	}
	all, left := 0, 0
	for i, m := range row {
		if m.name != "Metadata" && m.name != "Directory" {
			continue
		}
		var cards, kept []json.RawMessage
		if err := json.Unmarshal(m.value, &cards); err != nil {
			return nil, err
		}
		for _, card := range cards {
			var is struct {
				RatingKey string `json:"ratingKey"`
			}
			if err := json.Unmarshal(card, &is); err != nil {
				return nil, err
			}
			if !c.card(is.RatingKey) {
				kept = append(kept, card)
			}
		}
		all, left = all+len(cards), left+len(kept)
		row[i].value = jsonArray(kept)
	}
	if fresh, instead := c.row(jsonText(row, "hubIdentifier")); instead {
		return fresh, nil
	}
	if left == all {
		return raw, nil
	}
	if left == 0 {
		c.used[jsonText(row, "hubIdentifier")] = true
		return nil, nil
	}
	lowerCounts(row, all-left, left)
	return jsonObject(slices.DeleteFunc(row, func(m jsonMember) bool { return string(m.value) == "[]" })), nil
}

// lowerCounts takes gone off the counts of a row or page that has kept items left.
func lowerCounts(members []jsonMember, gone, kept int) {
	for i, m := range members {
		if n, err := strconv.Atoi(string(m.value)); err == nil && gone != 0 && (m.name == "size" || m.name == "totalSize") {
			members[i].value = []byte(strconv.Itoa(max(n-gone, kept)))
		}
	}
}

var xmlCounts = regexp.MustCompile(` (size|totalSize)="(\d+)"`)

func lowerXMLCounts(tag []byte, gone, kept int) []byte {
	if gone == 0 {
		return tag
	}
	return xmlCounts.ReplaceAllFunc(tag, func(attr []byte) []byte {
		m := xmlCounts.FindSubmatch(attr)
		n, _ := strconv.Atoi(string(m[2]))
		return []byte(" " + string(m[1]) + `="` + strconv.Itoa(max(n-gone, kept)) + `"`)
	})
}

func xmlAttr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (c *homeCutter) xml(body []byte) ([]byte, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	var head, tail, rows []byte // up to the first child, and after the last
	all, kept, went := 0, 0, false
	for {
		from := dec.InputOffset()
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch e := token.(type) {
		case xml.StartElement:
			if head == nil {
				head = body[:dec.InputOffset()]
				continue
			}
			if e.Name.Local != "Hub" {
				if err := dec.Skip(); err != nil {
					return nil, err
				}
				rows = append(rows, body[from:dec.InputOffset()]...)
				continue
			}
			all++
			row, err := c.xmlRow(dec, e, body, from)
			if err != nil {
				return nil, err
			}
			if went = row == nil; !went {
				kept++
				rows = append(rows, row...)
			}
			continue
		case xml.EndElement:
			tail = body[from:]
			first := c.first()
			for i := range first {
				first[i] = append(slices.Clone(first[i]), '\n')
			}
			if kept += len(first); kept == 0 {
				return nil, nil
			}
			// The end of the line after the container comes before its rows.
			lead := len(rows) - len(bytes.TrimLeft(rows, "\r\n"))
			return slices.Concat(lowerXMLCounts(slices.Clone(head), all-kept, kept), rows[:lead], bytes.Join(first, nil), rows[lead:], tail), nil
		}
		if head != nil && !went { // the end of its line went with a row
			rows = append(rows, body[from:dec.InputOffset()]...)
		}
		went = false
	}
}

func (c *homeCutter) xmlRow(dec *xml.Decoder, start xml.StartElement, body []byte, from int64) ([]byte, error) {
	tag := body[from:dec.InputOffset()]
	var inside []byte
	cards, kept, went := 0, 0, false
	for {
		from := dec.InputOffset()
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
		goes := false
		if e, ok := token.(xml.StartElement); ok {
			key := xmlAttr(e, "ratingKey")
			if err := dec.Skip(); err != nil {
				return nil, err
			}
			if key != "" {
				cards++
				if goes = c.card(key); !goes {
					kept++
				}
			}
		}
		if !goes && !(went && isXMLText(token)) {
			inside = append(inside, body[from:dec.InputOffset()]...)
		}
		if _, ok := token.(xml.EndElement); ok {
			if fresh, instead := c.row(xmlAttr(start, "hubIdentifier")); instead {
				return fresh, nil
			}
			if cards > 0 && kept == 0 {
				c.used[xmlAttr(start, "hubIdentifier")] = true
				return nil, nil
			}
			return slices.Concat(lowerXMLCounts(slices.Clone(tag), cards-kept, kept), inside), nil
		}
		went = goes
	}
}

func isXMLText(token xml.Token) bool {
	_, ok := token.(xml.CharData)
	return ok
}
