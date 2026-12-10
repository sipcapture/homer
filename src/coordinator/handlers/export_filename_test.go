// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"fmt"
	"mime"
	"strings"
	"testing"
)

// The export file is named after the session id, which is a SIP Call-ID or
// whatever the export or share request put there. It was copied into the
// quoted filename of Content-Disposition with only a few characters replaced,
// so a quote in it ended the parameter and the rest was read as parameters of
// its own. A share link could that way pick the name and the extension of the
// file the visitor's browser saved.
func TestExportFilenameCannotAddHeaderParameters(t *testing.T) {
	for _, id := range []string{
		`a"; filename*=UTF-8''invoice.html; x="`,
		`a";filename=evil.bat;"`,
		"call\r\nSet-Cookie: x=1",
		`..\..\windows\system.ini`,
		"../../etc/passwd",
		"звонок-1@host",
		"",
		strings.Repeat(`"`, 500),
	} {
		name := exportFilenameForSessionIDs([]string{id}, "pcap")
		header := fmt.Sprintf(`attachment; filename="%s"`, name)
		disposition, params, err := mime.ParseMediaType(header)
		if err != nil {
			t.Fatalf("id %q: header %q does not parse: %v", id, header, err)
		}
		if disposition != "attachment" || len(params) != 1 || params["filename"] != name {
			t.Fatalf("id %q: header %q carries %v", id, header, params)
		}
		if !strings.HasPrefix(name, "homer_") || !strings.HasSuffix(name, ".pcap") || len(name) > len("homer_.pcap")+64 {
			t.Fatalf("id %q: name %q", id, name)
		}
		if strings.ContainsAny(name, "\"\\/;\r\n ") {
			t.Fatalf("id %q: name %q keeps a separator", id, name)
		}
	}

	// Ordinary ids keep a readable name.
	for id, want := range map[string]string{
		"1-2468@127.0.0.1":         "homer_1-2468_127.0.0.1.txt",
		"a84b4c76e66710@pc33.test": "homer_a84b4c76e66710_pc33.test.txt",
	} {
		if got := exportFilenameForSessionIDs([]string{id}, "txt"); got != want {
			t.Fatalf("id %q: got %q want %q", id, got, want)
		}
	}
	if got := exportFilenameForSessionIDs([]string{"a", `b"`}, "pcap"); got != "homer_multi_2_sessions.pcap" {
		t.Fatalf("several ids: got %q", got)
	}
}
