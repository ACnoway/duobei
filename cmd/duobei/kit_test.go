package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/kit"
)

func TestKitDecrypt(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "recovery.duobei-kit.enc")
	out := filepath.Join(dir, "kit.tar.gz")
	pass := "  independent passphrase  "
	const name, document = "repo_credentials.json", `{"resticPassword":"private contents"}`
	var bundle bytes.Buffer
	gw := gzip.NewWriter(&bundle)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(document))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, document); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	enc, err := kit.EncryptKitBytes(bundle.Bytes(), pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, enc, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"decrypt", "--in", in, "--out", out}
	run := func(args []string, input string, want int) {
		t.Helper()
		var log bytes.Buffer
		code := runKit(args, strings.NewReader(input), &log)
		if code != want || strings.Contains(log.String(), strings.TrimSpace(pass)) || strings.Contains(log.String(), "private contents") {
			t.Fatalf("unexpected status %d (want %d) or secret in diagnostic", code, want)
		}
	}
	run(append(args, "--passphrase="+pass), "", 2)
	run(args, "incorrect", 1)
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatal("created output before authentication")
	}
	run(args, pass+"\r\n", 0)
	info, err := os.Stat(out)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal("output missing or not private")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != name || hdr.Mode != 0o600 {
		t.Fatal("invalid recovery document")
	}
	contents, err := io.ReadAll(tr)
	if err != nil || string(contents) != document {
		t.Fatal("incorrect document contents")
	}
	run(args, pass, 1)
	if current, err := os.Stat(out); err != nil || !os.SameFile(info, current) {
		t.Fatal("existing output replaced")
	}
	if runtime.GOOS != "windows" {
		passFile := filepath.Join(dir, "kit.pass")
		if err := os.WriteFile(passFile, []byte(pass+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fileArgs := []string{"decrypt", "--in", in, "--out", out + ".new", "--passphrase-file", passFile}
		run(fileArgs, "", 0)
		if err := os.Chmod(passFile, 0o644); err != nil {
			t.Fatal(err)
		}
		fileArgs[4] = out + ".unsafe"
		run(fileArgs, "", 1)
	}
	var env kit.EncryptedKitEnvelope
	if err := json.Unmarshal(enc, &env); err != nil {
		t.Fatal(err)
	}
	first := "A"
	if env.CipherB64[0] == 'A' {
		first = "B"
	}
	env.CipherB64 = first + env.CipherB64[1:]
	bad, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	args[4] = out + ".tampered"
	run(args, pass, 1)
	if _, err := os.Lstat(args[4]); !os.IsNotExist(err) {
		t.Fatal("created output for tampered kit")
	}
}
