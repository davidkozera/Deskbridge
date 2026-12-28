// Package connfile reads and writes the file that saved connections are
// exported to: a CSV file with one connection per row, which opens in any
// spreadsheet program. It holds passwords as plain text, so that it can be
// loaded on another PC or another Windows account.
package connfile

import (
	"bytes"
	"encoding/csv"
	"errors"
	"strconv"
	"strings"

	"deskbridge/internal/proto"
)

// Display values other than a display's index (counted from 0).
const (
	DisplayNotSet = -2
	DisplayAll    = -1
)

// MaxConnections bounds how many rows are read from a file.
const MaxConnections = 50

// Connection is one row.
type Connection struct {
	Name, Host, Port, Password string
	Width, Height              int // 0, 0: leave the remote display's resolution as it is
	Display                    int // DisplayNotSet, DisplayAll, or a display's index

	// The connection's own settings. HasSettings is false for a row
	// without them, which then takes whatever the client is set to.
	HasSettings                                      bool
	FPS, Quality                                     int
	Sound, AllowSleep, CopyPaste, Video, FastCapture bool

	// The colour and icon of the connection's tab, by name ("Blue",
	// "Laptop"); empty for none.
	Colour, Icon string

	// RelayOnly is set for a connection that is always to be made through
	// the internet relay, never by the PC's own address.
	RelayOnly bool
}

var header = []string{"Name", "Computer", "Port", "Password", "Resolution", "Display",
	"Frames per second", "Quality", "Sound", "Allow sleep", "Copy and paste", "Video for motion", "Fast capture",
	"Colour", "Icon", "Always use relay"}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func isYes(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "y", "true", "1", "on":
		return true
	}
	return false
}

// Encode writes the connections as CSV, with a header row. It starts with
// a byte-order mark so that spreadsheet programs read names with accents
// correctly.
func Encode(list []Connection) []byte {
	var b bytes.Buffer
	b.WriteString("\xEF\xBB\xBF")
	w := csv.NewWriter(&b)
	w.UseCRLF = true
	w.Write(header)
	for _, c := range list {
		res, display := "", ""
		if c.Width > 0 && c.Height > 0 {
			res = strconv.Itoa(c.Width) + "x" + strconv.Itoa(c.Height)
		}
		switch {
		case c.Display == DisplayAll:
			display = "all"
		case c.Display >= 0:
			display = strconv.Itoa(c.Display + 1)
		}
		row := []string{c.Name, c.Host, c.Port, c.Password, res, display}
		if c.HasSettings {
			row = append(row, strconv.Itoa(c.FPS), strconv.Itoa(c.Quality), yesNo(c.Sound), yesNo(c.AllowSleep),
				yesNo(c.CopyPaste), yesNo(c.Video), yesNo(c.FastCapture))
		}
		if c.Colour != "" || c.Icon != "" {
			for len(row) < 13 { // a row without settings: leave those columns empty
				row = append(row, "")
			}
			row = append(row, c.Colour, c.Icon)
		}
		if c.RelayOnly {
			for len(row) < 15 {
				row = append(row, "")
			}
			row = append(row, "yes")
		}
		w.Write(row)
	}
	w.Flush()
	return b.Bytes()
}

// clean removes what cannot be part of a name or a computer's address.
func clean(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '|' || r < ' ' || r == 0x7F {
			return -1
		}
		return r
	}, s))
}

// Decode reads a file written by Encode, or one made by hand with the same
// columns. Rows without a computer are left out; skipped says how many.
// The header row is optional, and columns after the second may be missing
// (files from before version 1.7.0 have no settings columns, and ones from
// before 1.14.0 no colour or icon).
func Decode(data []byte) (list []Connection, skipped int, err error) {
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1 // rows may be of different lengths
	r.TrimLeadingSpace = true
	rows, err := r.ReadAll()
	if err != nil {
		return nil, 0, errors.New("it is not a CSV file Deskbridge can read")
	}
	seen := map[string]bool{}
	for i, row := range rows {
		field := func(n int) string {
			if n < len(row) {
				return row[n]
			}
			return ""
		}
		if i == 0 && strings.EqualFold(strings.TrimSpace(field(0)), header[0]) && strings.EqualFold(strings.TrimSpace(field(1)), header[1]) {
			continue
		}
		if len(row) == 1 && strings.TrimSpace(row[0]) == "" {
			continue // an empty line
		}
		c := Connection{Name: clean(field(0)), Host: clean(field(1)), Port: strings.TrimSpace(field(2)), Password: field(3), Display: DisplayNotSet}
		if c.Host == "" || strings.ContainsAny(c.Host, " \t") {
			skipped++
			continue
		}
		if c.Name == "" {
			c.Name = c.Host
		}
		if seen[strings.ToLower(c.Name)] {
			skipped++
			continue
		}
		if n, err := strconv.Atoi(c.Port); err != nil || n <= 0 || n > 65535 {
			c.Port = proto.DefaultPort
		}
		if strings.ContainsAny(c.Password, "\r\n") || len(c.Password) > 256 {
			c.Password = ""
		}
		if w, h, ok := strings.Cut(strings.ToLower(strings.ReplaceAll(field(4), " ", "")), "x"); ok {
			wn, err1 := strconv.Atoi(w)
			hn, err2 := strconv.Atoi(h)
			if err1 == nil && err2 == nil && wn >= 320 && hn >= 200 && wn <= 65535 && hn <= 65535 {
				c.Width, c.Height = wn, hn
			}
		}
		switch d := strings.ToLower(strings.TrimSpace(field(5))); {
		case d == "all":
			c.Display = DisplayAll
		case d != "":
			if n, err := strconv.Atoi(d); err == nil && n >= 1 && n <= 16 {
				c.Display = n - 1
			}
		}
		// Settings count only if the row gives a sensible frame rate and
		// quality; the yes/no columns then default to no.
		fps, err1 := strconv.Atoi(strings.TrimSpace(field(6)))
		quality, err2 := strconv.Atoi(strings.TrimSpace(field(7)))
		if err1 == nil && err2 == nil && fps >= 1 && fps <= 120 && quality >= 1 && quality <= 100 {
			c.HasSettings, c.FPS, c.Quality = true, fps, quality
			c.Sound, c.AllowSleep, c.CopyPaste = isYes(field(8)), isYes(field(9)), isYes(field(10))
			c.Video, c.FastCapture = isYes(field(11)), isYes(field(12))
		}
		if s := clean(field(13)); len(s) <= 32 {
			c.Colour = s
		}
		if s := clean(field(14)); len(s) <= 32 {
			c.Icon = s
		}
		c.RelayOnly = isYes(field(15))
		if len(list) >= MaxConnections {
			skipped++
			continue
		}
		seen[strings.ToLower(c.Name)] = true
		list = append(list, c)
	}
	if len(list) == 0 && skipped == 0 {
		return nil, 0, errors.New("it holds no connections")
	}
	return list, skipped, nil
}
