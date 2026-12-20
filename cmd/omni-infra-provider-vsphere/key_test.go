// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveServiceAccountKey(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	keyFile := write("key", "c2VjcmV0\n")
	emptyFile := write("empty", " \n")

	for _, tc := range []struct {
		name    string
		key     string
		keyFile string
		want    string
		wantErr bool
	}{
		{name: "key only", key: "abc", want: "abc"},
		{name: "neither", want: ""},
		{name: "file, trailing line break dropped", keyFile: keyFile, want: "c2VjcmV0"},
		{name: "both", key: "abc", keyFile: keyFile, wantErr: true},
		{name: "empty file", keyFile: emptyFile, wantErr: true},
		{name: "missing file", keyFile: filepath.Join(dir, "missing"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveServiceAccountKey(tc.key, tc.keyFile)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("resolveServiceAccountKey() = %q, %v; want %q, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
