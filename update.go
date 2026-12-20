package main

// `paddock update`: Paddock updates itself only to commits signed by a key pinned on this
// Mac. The keys are assets/allowed_signers as `paddock install` found them in the Paddock
// first installed here, kept root-owned in /opt/paddock (`pinSigners`), where no update
// can change them. An update checks, before anything of it runs:
//
//   - that the newest commit on main follows the installed one (a fast-forward), every
//     commit between them included;
//   - that each of those commits carries a good SSH signature by a pinned key, with
//     /usr/bin/ssh-keygen and the pinned file alone, and that the signed text with its
//     signature is the commit GitHub named (its SHA-1), so the parents and tree the check
//     reads are the commit's own;
//   - that the source downloaded for the newest commit is exactly that commit's tree.
//
// Only then does it run that source's install.sh, which builds it and runs setup. Anything
// else is refused with "Update not installed: …", in its output and in setup.log.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	paddockRepo = "tbgihu/paddock"
	codeload    = "https://codeload.github.com"
	sshKeygen   = "/usr/bin/ssh-keygen"
)

// sourceCommit is the full commit this build was made from, set with -ldflags by
// the installer. A build without one can't tell what is new, so it can't
// update itself.
var sourceCommit = ""

// untrusted is why an update was refused, in the words a person reads.
type untrusted string

func (u untrusted) Error() string { return "Update not installed: " + string(u) }

const errUnsigned = untrusted("not signed by a trusted key.")

// source is where an update comes from: GitHub's API and its source archives, and the
// pinned keys.
type source struct {
	api, archives, signers string
}

// ghCommit is a commit as GitHub's API describes it, with the text that was signed and
// its signature as they are in the commit.
type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Verification struct {
			Signature *string `json:"signature"`
			Payload   *string `json:"payload"`
		} `json:"verification"`
	} `json:"commit"`
}

func updateCmd() error {
	log := setupLog()
	if log != nil {
		defer log.Close()
	}
	refuse := func(err error) error {
		if log != nil {
			fmt.Fprintf(log, "%s paddock update: %v\n", time.Now().Format(time.RFC3339), err)
		}
		return err
	}
	if sourceCommit == "" {
		return errors.New("this Paddock was built without its commit, so it can't tell what is new: install it again from a download you checked (README, Check the download first)")
	}
	ctx := context.Background()
	src := source{api: apiURL, archives: codeload, signers: signersPath}
	fmt.Println("Checking for a newer Paddock…")
	newest, err := src.newest(ctx)
	if err != nil {
		return fmt.Errorf("couldn't reach GitHub: %w", err)
	}
	if newest == sourceCommit {
		fmt.Println("Paddock is up to date.")
		return nil
	}
	dir, err := os.MkdirTemp("", "paddock-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tree, err := src.verify(ctx, sourceCommit, newest)
	if err == nil {
		err = src.download(ctx, newest, tree, dir)
	}
	if err != nil {
		var refused untrusted
		if errors.As(err, &refused) {
			return refuse(err)
		}
		return err
	}
	fmt.Printf("Installing Paddock %s, signed by a trusted key…\n", newest[:7])
	c := exec.Command("/bin/bash", filepath.Join(dir, "install.sh"))
	c.Env = append(os.Environ(), "PADDOCK_COMMIT="+newest)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// newest is the commit main is at.
func (s source) newest(ctx context.Context) (string, error) {
	var c ghCommit
	if err := getJSON(ctx, s.api+"/repos/"+paddockRepo+"/commits/main", &c); err != nil {
		return "", err
	}
	if len(c.SHA) != 40 {
		return "", fmt.Errorf("GitHub named no commit for main")
	}
	return c.SHA, nil
}

// verify checks every commit from old (excluded) to new, and returns new's tree.
func (s source) verify(ctx context.Context, old, new string) (string, error) {
	if _, err := os.Stat(s.signers); err != nil {
		return "", untrusted("no trusted keys are pinned on this Mac. Run `paddock setup`, then update again.")
	}
	var cmp struct {
		Status  string     `json:"status"`
		Total   int        `json:"total_commits"`
		Commits []ghCommit `json:"commits"`
	}
	if err := getJSON(ctx, s.api+"/repos/"+paddockRepo+"/compare/"+old+"..."+new, &cmp); err != nil {
		return "", fmt.Errorf("couldn't reach GitHub: %w", err)
	}
	if cmp.Status != "ahead" {
		return "", untrusted("its history does not follow this one (not a fast-forward).")
	}
	if cmp.Total != len(cmp.Commits) || len(cmp.Commits) == 0 {
		return "", untrusted("there are too many new commits to check at once. Install it again from a download you checked (README, Check the download first).")
	}
	known := map[string]bool{old: true}
	tree := ""
	for _, c := range cmp.Commits {
		text, err := s.checkCommit(c)
		if err != nil {
			return "", err
		}
		parents, t := headers(text)
		for _, p := range parents {
			if !known[p] { // every commit hangs on the installed one or on one checked here
				return "", untrusted("its history does not follow this one (not a fast-forward).")
			}
		}
		known[c.SHA], tree = true, t
	}
	if cmp.Commits[len(cmp.Commits)-1].SHA != new {
		return "", untrusted("its history does not follow this one (not a fast-forward).")
	}
	return tree, nil
}

// checkCommit returns the text of commit c once its signature is good, by a pinned key,
// and the text with its signature is the commit c names.
func (s source) checkCommit(c ghCommit) (string, error) {
	v := c.Commit.Verification
	if v.Signature == nil || v.Payload == nil || *v.Signature == "" {
		return "", fmt.Errorf("%w (%s)", errUnsigned, short(c.SHA))
	}
	text, sig := *v.Payload, *v.Signature
	end := strings.Index(text, "\n\n")
	if end < 0 {
		return "", fmt.Errorf("%w (%s)", errUnsigned, short(c.SHA))
	}
	// Git keeps the signature as the last header, each line after the first indented.
	// GitHub's answer drops the signature's trailing blank lines, so a few are tried.
	header := "gpgsig " + strings.ReplaceAll(strings.TrimRight(sig, "\n"), "\n", "\n ") + "\n"
	same := false
	for blank := 0; blank < 3 && !same; blank, header = blank+1, header+" \n" {
		object := text[:end+1] + header + text[end+1:]
		same = objectID("commit", []byte(object)) == c.SHA
	}
	if !same {
		return "", fmt.Errorf("%w (%s)", errUnsigned, short(c.SHA))
	}
	if err := verifySignature(s.signers, text, sig, "git"); err != nil {
		return "", fmt.Errorf("%w (%s)", errUnsigned, short(c.SHA))
	}
	return text, nil
}

// verifySignature checks that sig is a good SSH signature of text, in namespace, by a
// key in the allowed signers file signers.
func verifySignature(signers, text, sig, namespace string) error {
	dir, err := os.MkdirTemp("", "paddock-signature-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	sigFile := filepath.Join(dir, "signature")
	if err := os.WriteFile(sigFile, []byte(sig), 0o600); err != nil {
		return err
	}
	out, err := exec.Command(sshKeygen, "-Y", "find-principals", "-f", signers, "-s", sigFile).Output()
	principal, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if err != nil || principal == "" {
		return errUnsigned
	}
	check := exec.Command(sshKeygen, "-Y", "verify", "-f", signers, "-I", principal, "-n", namespace, "-s", sigFile)
	check.Stdin = strings.NewReader(text)
	if check.Run() != nil {
		return errUnsigned
	}
	return nil
}

// headers reads a commit's parents and tree.
func headers(text string) (parents []string, tree string) {
	head, _, _ := strings.Cut(text, "\n\n")
	for _, line := range strings.Split(head, "\n") {
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			parents = append(parents, p)
		} else if t, ok := strings.CutPrefix(line, "tree "); ok {
			tree = t
		}
	}
	return parents, tree
}

func short(sha string) string { return sha[:min(len(sha), 12)] }

// download unpacks commit's source into dir, and refuses it unless it is exactly tree.
func (s source) download(ctx context.Context, commit, tree, dir string) error {
	var archive bytes.Buffer
	if err := fetch(ctx, s.archives+"/"+paddockRepo+"/tar.gz/"+commit, &archive); err != nil {
		return fmt.Errorf("couldn't download Paddock: %w", err)
	}
	if err := unpack(&archive, dir); err != nil {
		return fmt.Errorf("%w (%s: %v)", errUnsigned, short(commit), err)
	}
	got, err := treeHash(dir)
	if err != nil {
		return err
	}
	if got != tree {
		return fmt.Errorf("%w (%s: the download is not the signed commit)", errUnsigned, short(commit))
	}
	return nil
}

// unpack writes the files of a GitHub source archive into dir, without its top folder.
func unpack(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, name, _ := strings.Cut(h.Name, "/")
		if h.Typeflag == tar.TypeXGlobalHeader || name == "" {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("a path outside the archive: %s", h.Name)
		}
		path := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(path, 0o755)
		case tar.TypeSymlink:
			err = os.Symlink(h.Linkname, path)
		case tar.TypeReg:
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			var f *os.File
			if f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode); err == nil {
				_, err = io.Copy(f, tr)
				if cerr := f.Close(); err == nil {
					err = cerr
				}
			}
		default:
			err = fmt.Errorf("an entry of an unknown kind: %s", h.Name)
		}
		if err != nil {
			return err
		}
	}
}

// treeHash is the git tree object ID of dir: what a commit's "tree" names.
func treeHash(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	type entry struct{ mode, name, key, id string }
	var list []entry
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		var mode, id, key = "100644", "", e.Name()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return "", err
			}
			mode, id = "120000", objectID("blob", []byte(target))
		case info.IsDir():
			mode, key = "40000", key+"/"
			if id, err = treeHash(path); err != nil {
				return "", err
			}
		default:
			b, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			if info.Mode()&0o111 != 0 {
				mode = "100755"
			}
			id = objectID("blob", b)
		}
		list = append(list, entry{mode, e.Name(), key, id})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key }) // git sorts a folder as name + "/"
	var b bytes.Buffer
	for _, e := range list {
		raw, _ := hex.DecodeString(e.id)
		fmt.Fprintf(&b, "%s %s\x00%s", e.mode, e.name, raw)
	}
	return objectID("tree", b.Bytes()), nil
}

func objectID(kind string, b []byte) string {
	sum := sha1.Sum(append([]byte(fmt.Sprintf("%s %d\x00", kind, len(b))), b...))
	return hex.EncodeToString(sum[:])
}
