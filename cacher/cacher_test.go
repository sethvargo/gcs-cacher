package cacher

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

// testEntry is a directory when its name ends in a slash.
type testEntry struct {
	name string
	mode int64
	body string
}

// TestCacher_Restore doesn't call t.Parallel, because the relative_target
// subtest changes the working directory.
func TestCacher_Restore(t *testing.T) {
	// All paths except entry names are relative to a temporary directory that
	// starts with an empty "target" and an "outside/file".
	cases := []struct {
		name     string
		dir      string
		files    map[string]string
		symlinks map[string]string

		// absSymlinks are symlinks that point to an absolute path.
		absSymlinks map[string]string
		entries     []*testEntry

		// wantTree lists what the restore adds. Directories end in a slash.
		wantTree  map[string]string
		wantModes map[string]fs.FileMode
		wantErr   string
	}{
		{
			name: "escape_parent",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "../new",
					mode: 0o600,
					body: "evil",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_after_descending",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "a/../../outside/file",
					mode: 0o600,
					body: "evil",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_directory",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "../new/",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_symlink_to_file",
			dir:  "target",
			symlinks: map[string]string{
				"target/link": "../outside/file",
			},
			entries: []*testEntry{
				{
					name: "link",
					mode: 0o600,
					body: "evil",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_through_symlink",
			dir:  "target",
			symlinks: map[string]string{
				"target/link": "../outside",
			},
			entries: []*testEntry{
				{
					name: "link/file",
					mode: 0o600,
					body: "evil",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_through_symlink_missing_parent",
			dir:  "target",
			symlinks: map[string]string{
				"target/link": "../outside",
			},
			entries: []*testEntry{
				{
					name: "link/new/file",
					mode: 0o600,
					body: "evil",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			name: "escape_directory_through_symlink",
			dir:  "target",
			symlinks: map[string]string{
				"target/link": "../outside",
			},
			entries: []*testEntry{
				{
					name: "link/new/",
				},
			},
			wantErr: "path escapes from parent",
		},
		{
			// os.Root refuses every absolute symlink, wherever it points.
			name: "absolute_symlink_inside_target",
			dir:  "target",
			files: map[string]string{
				"target/file": "old",
			},
			absSymlinks: map[string]string{
				"target/link": "target/file",
			},
			entries: []*testEntry{
				{
					name: "link",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "old",
			},
			wantErr: "path escapes from parent",
		},
		{
			// Save writes this for "vendor/vendor/file" when dir is "vendor".
			name: "absolute_path_stays_inside",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "/outside/file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/outside/":     "",
				"target/outside/file": "new",
			},
		},
		{
			// Save writes this when dir is "../target//".
			name: "parent_path_stays_inside",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "../target/file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "new",
			},
		},
		{
			name: "directories",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "./",
				},
				{
					name: "a/",
				},
				{
					name: "a/b/",
				},
				{
					name: "a/b/file",
					mode: 0o600,
					body: "new",
				},
				{
					name: "empty/",
				},
			},
			wantTree: map[string]string{
				"target/a/":       "",
				"target/a/b/":     "",
				"target/a/b/file": "new",
				"target/empty/":   "",
			},
		},
		{
			name: "missing_parents",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "a/b/one",
					mode: 0o600,
					body: "1",
				},
				{
					name: "a/b/two",
					mode: 0o600,
					body: "2",
				},
			},
			wantTree: map[string]string{
				"target/a/":      "",
				"target/a/b/":    "",
				"target/a/b/one": "1",
				"target/a/b/two": "2",
			},
		},
		{
			name: "modes",
			dir:  "target",
			entries: []*testEntry{
				{
					name: "readonly",
					mode: 0o400,
					body: "r",
				},
				{
					name: "executable",
					mode: 0o700,
					body: "x",
				},
				{
					name: "special",
					mode: 0o7700,
					body: "s",
				},
			},
			wantTree: map[string]string{
				"target/readonly":   "r",
				"target/executable": "x",
				"target/special":    "s",
			},
			wantModes: map[string]fs.FileMode{
				"target/readonly":   0o400,
				"target/executable": 0o700,
				"target/special":    0o700,
			},
		},
		{
			name: "existing_file",
			dir:  "target",
			files: map[string]string{
				"target/file": "old",
			},
			entries: []*testEntry{
				{
					name: "file",
					mode: 0o700,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "new",
			},
			wantModes: map[string]fs.FileMode{
				"target/file": 0o600,
			},
		},
		{
			name: "symlink_inside_target",
			dir:  "target",
			files: map[string]string{
				"target/file": "old",
			},
			symlinks: map[string]string{
				"target/link": "file",
			},
			entries: []*testEntry{
				{
					name: "link",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "new",
			},
		},
		{
			name: "missing_target",
			dir:  "missing/dir",
			entries: []*testEntry{
				{
					name: "file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"missing/":         "",
				"missing/dir/":     "",
				"missing/dir/file": "new",
			},
		},
		{
			name: "symlinked_target",
			dir:  "alias",
			symlinks: map[string]string{
				"alias": "target",
			},
			entries: []*testEntry{
				{
					name: "file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "new",
			},
		},
		{
			name: "unclean_target",
			dir:  "outside/..//target/.",
			entries: []*testEntry{
				{
					name: "file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"target/file": "new",
			},
		},
		{
			name: "parent_of_symlink_in_target",
			dir:  "outside/link/../dir",
			symlinks: map[string]string{
				"outside/link": "../target",
			},
			entries: []*testEntry{
				{
					name: "file",
					mode: 0o600,
					body: "new",
				},
			},
			wantTree: map[string]string{
				"outside/dir/":     "",
				"outside/dir/file": "new",
			},
		},
		{
			name: "path_too_long",
			dir:  "target",
			entries: []*testEntry{
				{
					name: strings.Repeat("d/", 3000) + "file",
					mode: 0o600,
					body: "new",
				},
			},
			wantErr: "path is longer than",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()
			for _, name := range []string{"target", "outside"} {
				if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			files := map[string]string{
				"outside/file": "original",
			}
			maps.Copy(files, tc.files)
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(base, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for name, link := range tc.symlinks {
				if err := os.Symlink(link, filepath.Join(base, name)); err != nil {
					t.Fatal(err)
				}
			}
			for name, link := range tc.absSymlinks {
				if err := os.Symlink(filepath.Join(base, link), filepath.Join(base, name)); err != nil {
					t.Fatal(err)
				}
			}

			c := testCacher(t, tc.entries)
			err := c.Restore(t.Context(), &RestoreRequest{
				Bucket: "bucket",
				Keys:   []string{"key"},
				// filepath.Join would clean the path, and some cases need it unclean.
				Dir: base + "/" + tc.dir,
			})
			if tc.wantErr == "" && err != nil {
				t.Errorf("expected %v to be %v", err, nil)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("expected %v to contain %q", err, tc.wantErr)
			}

			want := map[string]string{
				"target/":      "",
				"outside/":     "",
				"outside/file": "original",
			}
			maps.Copy(want, tc.wantTree)
			if got := testTree(t, base); !maps.Equal(got, want) {
				t.Errorf("expected %q to be %q", got, want)
			}

			for name, want := range tc.wantModes {
				info, err := os.Stat(filepath.Join(base, name))
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode(); got != want {
					t.Errorf("expected %v to be %v", got, want)
				}
			}
		})
	}

	t.Run("relative_target", func(t *testing.T) {
		t.Chdir(t.TempDir())

		c := testCacher(t, []*testEntry{
			{
				name: "a/file",
				mode: 0o600,
				body: "new",
			},
		})
		if err := c.Restore(t.Context(), &RestoreRequest{
			Bucket: "bucket",
			Keys:   []string{"key"},
			Dir:    ".",
		}); err != nil {
			t.Fatal(err)
		}

		want := map[string]string{
			"a/":     "",
			"a/file": "new",
		}
		if got := testTree(t, "."); !maps.Equal(got, want) {
			t.Errorf("expected %q to be %q", got, want)
		}
	})
}

// testCacher returns a Cacher whose bucket has one object, an archive of the
// entries.
func testCacher(tb testing.TB, entries []*testEntry) *Cacher {
	tb.Helper()

	var archive bytes.Buffer
	gzw := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gzw)
	for _, entry := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name: entry.name,
			Mode: entry.mode,
			Size: int64(len(entry.body)),
		}); err != nil {
			tb.Fatal(err)
		}
		if _, err := io.WriteString(tw, entry.body); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		tb.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		tb.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /b/bucket/o", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"bucket":"bucket","name":"key","updated":"2024-01-01T00:00:00Z"}]}`)
	})
	mux.HandleFunc("GET /bucket/key", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive.Bytes())
	})
	srv := httptest.NewServer(mux)
	tb.Cleanup(srv.Close)

	client, err := storage.NewClient(tb.Context(),
		option.WithEndpoint(srv.URL),
		option.WithHTTPClient(srv.Client()))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := client.Close(); err != nil {
			tb.Error(err)
		}
	})

	return &Cacher{
		client: client,
	}
}

// testTree returns the files and directories under dir, without symlinks.
// Directories end in a slash.
func testTree(tb testing.TB, dir string) map[string]string {
	tb.Helper()

	tree := make(map[string]string)
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		switch {
		case name == ".":
		case d.IsDir():
			tree[name+"/"] = ""
		case d.Type().IsRegular():
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			tree[name] = string(body)
		}
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
	return tree
}
