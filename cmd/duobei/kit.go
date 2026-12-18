package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/ACnoway/duobei/internal/kit"
)

const kitUsage = `Usage: duobei kit decrypt --in KIT.duobei-kit.enc --out NEW.tar.gz [--passphrase-file FILE]
Read the independent kit passphrase from a private file (0400/0600) or piped stdin.
The output contains plaintext credentials. Use a private directory; existing files are refused.`

func runKit(args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "decrypt" {
		fmt.Fprintln(stderr, kitUsage)
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			return 0
		}
		return 2
	}
	fs := flag.NewFlagSet("kit decrypt", flag.ContinueOnError)
	// Don't echo unknown options: a caller could mistakenly pass a password.
	fs.SetOutput(io.Discard)
	in := fs.String("in", "", "encrypted kit")
	out := fs.String("out", "", "new private tar.gz file")
	passFile := fs.String("passphrase-file", "", "private passphrase file")
	err := fs.Parse(args[1:])
	if err != nil || fs.NArg() != 0 || *in == "" || *out == "" || *out == "-" {
		fmt.Fprintln(stderr, kitUsage)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := decryptKitFile(*in, *out, *passFile, stdin); err != nil {
		fmt.Fprintln(stderr, "kit decrypt:", err)
		return 1
	}
	return 0
}

func openKitInput(path string, private bool) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) ||
		(private && info.Mode().Perm() != 0o400 && info.Mode().Perm() != 0o600) {
		_ = f.Close()
		return nil, errors.New("unsafe input file")
	}
	return f, nil
}

func kitPassphrase(path string, stdin io.Reader) ([]byte, error) {
	if path != "" {
		f, err := openKitInput(path, true)
		if err != nil {
			return nil, errors.New("use a private regular passphrase file (0400/0600) or piped stdin")
		}
		defer f.Close()
		stdin = f
	} else if f, ok := stdin.(*os.File); ok {
		if info, err := f.Stat(); err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return nil, errors.New("refusing terminal input; pipe a passphrase or use --passphrase-file")
		}
	}
	// V1 exports were submitted through a 2 MiB JSON endpoint. Preserve spaces.
	const limit = 2 << 20
	pass, err := io.ReadAll(io.LimitReader(stdin, limit+3))
	if bytes.HasSuffix(pass, []byte("\n")) {
		pass = bytes.TrimSuffix(pass[:len(pass)-1], []byte("\r"))
	}
	if err != nil || len(pass) == 0 || len(pass) > limit {
		clear(pass)
		return nil, errors.New("missing, oversized or unreadable passphrase")
	}
	return pass, nil
}

func decryptKitFile(input, output, passFile string, stdin io.Reader) error {
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return errors.New("output already exists or is inaccessible")
	}
	f, err := openKitInput(input, false)
	if err != nil {
		return errors.New("cannot open encrypted kit as a regular file")
	}
	enc, err := io.ReadAll(io.LimitReader(f, kit.MaxEnvelopeBytes+1))
	if closeErr := f.Close(); err != nil || closeErr != nil || len(enc) > kit.MaxEnvelopeBytes {
		return errors.New("unreadable or oversized recovery kit (limit 32 MiB)")
	}
	pass, err := kitPassphrase(passFile, stdin)
	if err != nil {
		return err
	}
	archive, err := kit.DecryptArchive(enc, pass)
	clear(pass)
	if err != nil {
		return errors.New("wrong passphrase, unsupported format or damaged recovery kit")
	}
	defer clear(archive)
	out, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.New("cannot create new private output file")
	}
	info, statErr := out.Stat()
	_, writeErr := out.Write(archive)
	if err := errors.Join(statErr, writeErr, out.Sync(), out.Close()); err != nil {
		if current, checkErr := os.Lstat(output); checkErr == nil && statErr == nil && os.SameFile(info, current) {
			_ = os.Remove(output)
		}
		return errors.New("write failed; check for a partial plaintext output file")
	}
	return nil
}
