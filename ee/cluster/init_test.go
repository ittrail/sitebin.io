//go:build ee

package cluster

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

var initNow = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

func initOpts() InitOptions {
	return InitOptions{Name: "node-a", Address: "127.0.0.1:7443", Version: "1.0.0", Now: initNow}
}

func TestInitMakesWriterOfEpochOne(t *testing.T) {
	dir := t.TempDir()
	cid, err := LoadOrCreateID(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Init(dir, initOpts())
	if err != nil {
		t.Fatal(err)
	}
	if st.Format != 1 || st.Epoch != 1 || st.Revision != 1 || st.ClusterID != cid || len(st.Nodes) != 1 {
		t.Fatalf("state = %+v", st)
	}
	n := st.Nodes[0]
	if st.Writer != n.ID || n.Name != "node-a" || n.Address != "127.0.0.1:7443" || !n.Serving ||
		!n.JoinedAt.Equal(initNow) || n.Version != "1.0.0" {
		t.Fatalf("node = %+v", n)
	}
	disk, err := NewStateStore(dir).Current()
	if err != nil || disk.Writer != st.Writer {
		t.Fatalf("on disk: %+v %v", disk, err)
	}
	id, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id.NodeID != n.ID || id.ClusterID != cid || id.Name != "node-a" {
		t.Fatalf("identity = %+v", id)
	}
	if n.Fingerprint != pki.Fingerprint(id.Cert) {
		t.Fatal("fingerprint differs from the certificate")
	}
	ca, err := LoadCA(dir)
	if err != nil || ca.Key == nil {
		t.Fatalf("CA: %v key=%v", err, ca != nil && ca.Key != nil)
	}
	if err := pki.VerifyNode(id.Cert, ca.Cert, initNow); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadID(dir); err != nil || got != cid {
		t.Fatalf("id changed: %q %v", got, err)
	}
}

func TestInitRefusesSecondInit(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "cluster", "cluster.json")
	before, _ := os.ReadFile(p)
	if _, err := Init(dir, initOpts()); !errors.Is(err, ErrClusterOn) {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("cluster.json changed")
	}
}

func TestInitRefusesLeftFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cluster"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cluster", "left"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(dir, initOpts()); !errors.Is(err, ErrLeft) {
		t.Fatalf("err = %v", err)
	}
}

func TestInitNeedsValidNameAndAddress(t *testing.T) {
	for name, o := range map[string]InitOptions{
		"bad name":   {Name: "Node_A", Address: "127.0.0.1:7443", Now: initNow},
		"no address": {Name: "node-a", Now: initNow},
		"bad port":   {Name: "node-a", Address: "127.0.0.1:0", Now: initNow},
		"no port":    {Name: "node-a", Address: "host", Now: initNow},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Init(dir, o); err == nil {
				t.Fatal("want an error")
			}
			for _, p := range []string{"cluster/cluster.json", "cluster/ca"} {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p))); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s exists: %v", p, err)
				}
			}
		})
	}
}

func TestInitKeepsInvalidID(t *testing.T) {
	dir := t.TempDir()
	idp := filepath.Join(dir, "cluster", "id")
	if err := os.MkdirAll(filepath.Dir(idp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idp, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(dir, initOpts()); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster", "cluster.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cluster.json: %v", err)
	}
	if b, _ := os.ReadFile(idp); string(b) != "garbage" {
		t.Fatalf("id file = %q", b)
	}
}

func TestInitFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes are not meaningful on Windows")
	}
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(filepath.Join(dir, "cluster"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode %o, want %o", p, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadIdentityRefusesMismatchedKey(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pki.EncodeKey(other)
	if err := os.WriteFile(filepath.Join(dir, "cluster", "node", "node.key"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIdentity(dir); err == nil {
		t.Fatal("want an error for a swapped key")
	}
}

func TestLoadIdentityAbsent(t *testing.T) {
	if _, err := LoadIdentity(t.TempDir()); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("err = %v", err)
	}
}

func TestSaveCAWithoutKey(t *testing.T) {
	dir := t.TempDir()
	ca, err := pki.NewCA(idC, initNow)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveCA(dir, &pki.CA{Cert: ca.Cert}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCA(dir)
	if err != nil || got.Key != nil {
		t.Fatalf("%v key=%v", err, got != nil && got.Key != nil)
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster", "ca", "ca.key")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ca.key written: %v", err)
	}
}

func TestIdentityTLSCertificateChain(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	id, _ := LoadIdentity(dir)
	ca, _ := LoadCA(dir)
	tc := id.TLSCertificate(ca.Cert)
	if len(tc.Certificate) != 2 || !bytes.Equal(tc.Certificate[0], id.Cert.Raw) || !bytes.Equal(tc.Certificate[1], ca.Cert.Raw) {
		t.Fatal("chain must be leaf, CA")
	}
}

func TestReadIDDoesNotCreate(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadID(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("dir not empty: %v", es)
	}
}
