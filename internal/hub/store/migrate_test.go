package store

import (
	"errors"
	"testing"
	"testing/fstest"
)

func TestEmbeddedMigrationsAreValid(t *testing.T) {
	t.Parallel()
	migs, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migs) == 0 || migs[0].Version != 1 || migs[0].Name != "inventory" {
		t.Fatalf("unexpected embedded migrations: %+v", migs)
	}
	for _, m := range migs {
		if m.SQL == "" {
			t.Errorf("migration %04d_%s is empty", m.Version, m.Name)
		}
	}
}

func TestLoadMigrations(t *testing.T) {
	t.Parallel()
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	tests := []struct {
		name     string
		fs       fstest.MapFS
		wantVers []int
		wantErr  bool
	}{
		{
			name:     "sorted regardless of directory order",
			fs:       fstest.MapFS{"0002_b.sql": file("B"), "0001_a.sql": file("A"), "0003_c.sql": file("C")},
			wantVers: []int{1, 2, 3},
		},
		{name: "empty set is fine", fs: fstest.MapFS{}, wantVers: nil},
		{name: "subdirectories ignored", fs: fstest.MapFS{"0001_a.sql": file("A"), "notes/x.txt": file("x")}, wantVers: []int{1}},
		{name: "gap", fs: fstest.MapFS{"0001_a.sql": file("A"), "0003_c.sql": file("C")}, wantErr: true},
		{name: "does not start at 1", fs: fstest.MapFS{"0002_b.sql": file("B")}, wantErr: true},
		{name: "duplicate version", fs: fstest.MapFS{"0001_a.sql": file("A"), "0001_b.sql": file("B")}, wantErr: true},
		{name: "bad name", fs: fstest.MapFS{"1_a.sql": file("A")}, wantErr: true},
		{name: "uppercase name", fs: fstest.MapFS{"0001_Init.sql": file("A")}, wantErr: true},
		{name: "wrong extension", fs: fstest.MapFS{"0001_a.txt": file("A")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			migs, err := LoadMigrations(tt.fs)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if !errors.Is(err, ErrBadMigrations) {
					t.Fatalf("err = %v, want ErrBadMigrations", err)
				}
				return
			}
			var got []int
			for _, m := range migs {
				got = append(got, m.Version)
			}
			if len(got) != len(tt.wantVers) {
				t.Fatalf("versions = %v, want %v", got, tt.wantVers)
			}
			for i := range got {
				if got[i] != tt.wantVers[i] {
					t.Fatalf("versions = %v, want %v", got, tt.wantVers)
				}
			}
		})
	}
}

func TestLoadMigrationsReadsBody(t *testing.T) {
	t.Parallel()
	migs, err := LoadMigrations(fstest.MapFS{"0001_init.sql": &fstest.MapFile{Data: []byte("SELECT 1;")}})
	if err != nil {
		t.Fatal(err)
	}
	if migs[0].SQL != "SELECT 1;" || migs[0].Name != "init" {
		t.Fatalf("unexpected migration: %+v", migs[0])
	}
}
