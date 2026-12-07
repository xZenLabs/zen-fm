package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testRoot(t *testing.T, opts Options) (*Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

func TestNormalizeRejectsTraversalAndAmbiguousPaths(t *testing.T) {
	for _, value := range []string{"../secret", "a/../secret", "a//b", "a/./b", "C:\\secret", "a\x00b"} {
		if _, err := Normalize(value); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Normalize(%q) = %v", value, err)
		}
	}
	for input, want := range map[string]string{"": ".", "/": ".", "/books/a.epub": "books/a.epub"} {
		if got, err := Normalize(input); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v", input, got, err)
		}
	}
}

func TestOpenCanonicalizesConfiguredRootSymlink(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	r, err := Open(link, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name() != resolved || r.Advanced() {
		t.Fatalf("canonical root = %q, advanced=%v; want %q", r.Name(), r.Advanced(), resolved)
	}
}

func TestRootSymlinkToLiteralRootEnablesAdvancedMode(t *testing.T) {
	link := filepath.Join(t.TempDir(), "literal-root")
	if err := os.Symlink(string(os.PathSeparator), link); err != nil {
		t.Fatal(err)
	}
	r, err := Open(link, Options{})
	if err != nil {
		t.Skipf("literal root unavailable: %v", err)
	}
	defer r.Close()
	if r.Name() != string(os.PathSeparator) || !r.Advanced() {
		t.Fatalf("root symlink bypassed advanced classification: %q %v", r.Name(), r.Advanced())
	}
}

func TestCRUDSearchCopyAndChecksum(t *testing.T) {
	r, _ := testRoot(t, Options{})
	if _, err := r.Mkdir("books"); err != nil {
		t.Fatal(err)
	}
	entry, err := r.Write("books/Hello.txt", strings.NewReader("zen"), false)
	if err != nil || entry.Size != 3 {
		t.Fatalf("write: %+v %v", entry, err)
	}
	if _, err := r.Write("books/Hello.txt", strings.NewReader("again"), false); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	data, err := r.ReadContent("books/Hello.txt")
	if err != nil || string(data) != "zen" {
		t.Fatalf("read: %q %v", data, err)
	}
	result, err := r.Search(context.Background(), "/", "hello", true, 10)
	if err != nil || len(result.Entries) != 1 {
		t.Fatalf("search: %+v %v", result, err)
	}
	if _, err := r.Copy(context.Background(), "books", "backup", false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Move("backup/Hello.txt", "backup/Renamed.txt", false); err != nil {
		t.Fatal(err)
	}
	digest, err := r.Checksum(context.Background(), "backup/Renamed.txt")
	if err != nil || digest != "92e4accd3d41d63fe7698c06c990e5a78916d6dfe3f6d498e46d9db1128c2ac9" {
		t.Fatalf("checksum: %q %v", digest, err)
	}
	if err := r.Delete("backup", true); err != nil {
		t.Fatal(err)
	}
}

func TestInternalDirectoryIsHiddenAndPublishesWithoutCopy(t *testing.T) {
	r, _ := testRoot(t, Options{})
	internal, internalPath, err := r.OpenInternalDirectory(".zenfm-internal-uploads")
	if err != nil {
		t.Fatal(err)
	}
	defer internal.Close()
	if internalPath != filepath.Join(r.Name(), ".zenfm-internal-uploads") {
		t.Fatalf("internal path = %q", internalPath)
	}
	partial, err := internal.OpenFile("upload.part", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := partial.WriteString("uploaded once"); err != nil {
		partial.Close()
		t.Fatal(err)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
	listing, err := r.List("/", true)
	if err != nil || len(listing.Entries) != 0 {
		t.Fatalf("private directory was listed: %+v %v", listing, err)
	}
	if _, err := r.Entry("/.zenfm-internal-uploads/upload.part"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("private upload was publicly addressable: %v", err)
	}
	moved, err := r.PublishTemporary(internal, "upload.part", "/book.epub", false)
	if err != nil || !moved {
		t.Fatalf("publish = %v, %v", moved, err)
	}
	if _, err := internal.Lstat("upload.part"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("renamed source survived: %v", err)
	}
	if data, err := r.ReadContent("/book.epub"); err != nil || string(data) != "uploaded once" {
		t.Fatalf("published content = %q, %v", data, err)
	}
}

func TestInternalDirectoryDoesNotClaimAnExistingUserDirectory(t *testing.T) {
	r, dir := testRoot(t, Options{})
	userDirectory := filepath.Join(dir, ".zenfm-internal-uploads")
	if err := os.Mkdir(userDirectory, 0o750); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(userDirectory, "abcdefghijklmnop.part")
	if err := os.WriteFile(userFile, []byte("user data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.OpenInternalDirectory(".zenfm-internal-uploads"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("claim existing directory = %v", err)
	}
	if data, err := os.ReadFile(userFile); err != nil || string(data) != "user data" {
		t.Fatalf("existing user file = %q, %v", data, err)
	}
}

func TestPublishTemporaryReportsCrossFilesystemFallback(t *testing.T) {
	r, _ := testRoot(t, Options{})
	internal, _, err := r.OpenInternalDirectory(".zenfm-internal-uploads")
	if err != nil {
		t.Fatal(err)
	}
	defer internal.Close()
	partial, err := internal.OpenFile("upload.part", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := partial.WriteString("fallback"); err != nil {
		partial.Close()
		t.Fatal(err)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
	r.renameForMove = func(*os.Root, string, *os.Root, string, bool) error { return syscall.EXDEV }
	if moved, err := r.PublishTemporary(internal, "upload.part", "/book.epub", false); err != nil || moved {
		t.Fatalf("cross-filesystem publish = %v, %v", moved, err)
	}
	if _, err := internal.Lstat("upload.part"); err != nil {
		t.Fatalf("fallback source was removed: %v", err)
	}
	if _, err := r.Entry("/book.epub"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("fallback destination exists: %v", err)
	}
}

func TestPublishTemporaryUsesPortableSameFilesystemRename(t *testing.T) {
	t.Run("unsupported", func(t *testing.T) {
		testPublishTemporaryPortableRename(t, errRenameNoReplaceUnsupported)
	})
	t.Run("operation not permitted", func(t *testing.T) {
		testPublishTemporaryPortableRename(t, syscall.EPERM)
	})
}

func testPublishTemporaryPortableRename(t *testing.T, renameErr error) {
	t.Helper()
	r, _ := testRoot(t, Options{})
	internal, _, err := r.OpenInternalDirectory(".zenfm-internal-uploads")
	if err != nil {
		t.Fatal(err)
	}
	defer internal.Close()
	partial, err := internal.OpenFile("upload.part", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := partial.WriteString("portable"); err != nil {
		partial.Close()
		t.Fatal(err)
	}
	if err := partial.Close(); err != nil {
		t.Fatal(err)
	}
	partialInfo, err := internal.Lstat("upload.part")
	if err != nil {
		t.Fatal(err)
	}
	r.renameForMove = func(*os.Root, string, *os.Root, string, bool) error { return renameErr }
	r.linkForMove = func(*os.Root, string, *os.Root, string) error { return syscall.EPERM }
	moved, err := r.PublishTemporary(internal, "upload.part", "/book.epub", false)
	if err != nil || !moved {
		t.Fatalf("portable publish = %v, %v", moved, err)
	}
	if data, err := r.ReadContent("/book.epub"); err != nil || string(data) != "portable" {
		t.Fatalf("portable content = %q, %v", data, err)
	}
	destinationInfo, err := os.Stat(filepath.Join(r.Name(), "book.epub"))
	if err != nil || !os.SameFile(partialInfo, destinationInfo) {
		t.Fatalf("portable publish copied instead of renamed: %v", err)
	}
}

func TestMoveUsesPortableSameFilesystemRename(t *testing.T) {
	r, _ := testRoot(t, Options{})
	if _, err := r.Write("source.txt", strings.NewReader("portable"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Mkdir("source-directory"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("source-directory/book.txt", strings.NewReader("book"), false); err != nil {
		t.Fatal(err)
	}
	r.renameForMove = func(sourceParent *os.Root, source string, destinationParent *os.Root, destination string, overwrite bool) error {
		if !overwrite {
			return errRenameNoReplaceUnsupported
		}
		return renameReplace(sourceParent, source, destinationParent, destination)
	}
	r.linkForMove = func(*os.Root, string, *os.Root, string) error { return syscall.EPERM }

	for _, move := range [][2]string{
		{"source.txt", "renamed.txt"},
		{"source-directory", "renamed-directory"},
	} {
		if _, err := r.Move(move[0], move[1], false); err != nil {
			t.Fatalf("move %q to %q: %v", move[0], move[1], err)
		}
		if _, err := r.Entry(move[0]); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("source %q survived: %v", move[0], err)
		}
	}
	if data, err := r.ReadContent("renamed.txt"); err != nil || string(data) != "portable" {
		t.Fatalf("renamed file = %q, %v", data, err)
	}
	if data, err := r.ReadContent("renamed-directory/book.txt"); err != nil || string(data) != "book" {
		t.Fatalf("renamed directory file = %q, %v", data, err)
	}
}

func TestCopySizeAndByteProgressIncludeNestedFiles(t *testing.T) {
	r, _ := testRoot(t, Options{})
	if _, err := r.Mkdir("source"); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"source/one.txt": "one", "source/two.txt": "second"} {
		if _, err := r.Write(name, strings.NewReader(content), false); err != nil {
			t.Fatal(err)
		}
	}
	total, err := r.CopySize(context.Background(), "/source")
	if err != nil || total != 9 {
		t.Fatalf("copy size = %d, %v; want 9", total, err)
	}
	var copied int64
	if _, err := r.CopyWithByteProgress(context.Background(), "/source", "/destination", false, func(written int64) { copied += written }); err != nil {
		t.Fatal(err)
	}
	if copied != total {
		t.Fatalf("copy progress = %d, want %d", copied, total)
	}
}

func TestCopyAndMoveCanExplicitlyReplaceDirectories(t *testing.T) {
	r, directory := testRoot(t, Options{})
	for _, name := range []string{"copy-source", "copy-target", "move-source", "move-target"} {
		if _, err := r.Mkdir(name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Write("copy-source/new.txt", strings.NewReader("copied"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("copy-target/old.txt", strings.NewReader("old"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Copy(context.Background(), "copy-source", "copy-target", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-overwrite copy returned %v", err)
	}
	if _, err := r.Copy(context.Background(), "copy-source", "copy-target", true); err != nil {
		t.Fatal(err)
	}
	if data, err := r.ReadContent("copy-target/new.txt"); err != nil || string(data) != "copied" {
		t.Fatalf("copied replacement = %q, %v", data, err)
	}
	if _, err := r.Entry("copy-target/old.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old copy target survived: %v", err)
	}
	if _, err := r.Write("move-source/new.txt", strings.NewReader("moved"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("move-target/old.txt", strings.NewReader("old"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Move("move-source", "move-target", true); err != nil {
		t.Fatal(err)
	}
	if data, err := r.ReadContent("move-target/new.txt"); err != nil || string(data) != "moved" {
		t.Fatalf("moved replacement = %q, %v", data, err)
	}
	if _, err := r.Entry("move-source"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("move source survived: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".zenfm-replaced-") {
			t.Fatalf("replacement backup leaked: %s", entry.Name())
		}
	}
}

func TestMoveDoesNotBackUpCaseInsensitiveAliasOfSource(t *testing.T) {
	r, directory := testRoot(t, Options{})
	if _, err := r.Mkdir("Books"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("Books/book.txt", strings.NewReader("book"), false); err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Lstat(filepath.Join(directory, "books"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("filesystem is case-sensitive")
	}
	if err != nil {
		t.Fatal(err)
	}
	sourceInfo, err := os.Lstat(filepath.Join(directory, "Books"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(sourceInfo, aliasInfo) {
		t.Skip("case variants are distinct filesystem objects")
	}

	if _, err := r.Move("Books", "books", false); err != nil {
		t.Fatalf("case-only directory rename: %v", err)
	}
	if data, err := r.ReadContent("books/book.txt"); err != nil || string(data) != "book" {
		t.Fatalf("renamed directory file = %q, %v", data, err)
	}
}

func TestCopyAllowsExplicitSamePathReplacementAndRejectsDirectoryDescendant(t *testing.T) {
	r, _ := testRoot(t, Options{})
	if _, err := r.Mkdir("tree"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("tree/keep.txt", strings.NewReader("keep"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Copy(context.Background(), "tree", "tree", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-overwrite same-path copy returned %v", err)
	}
	if _, err := r.Copy(context.Background(), "tree", "tree", true); err != nil {
		t.Fatalf("overwrite same-path copy returned %v", err)
	}
	if data, err := r.ReadContent("tree/keep.txt"); err != nil || string(data) != "keep" {
		t.Fatalf("same-path copy damaged source: %q %v", data, err)
	}
	if _, err := r.Copy(context.Background(), "tree", "tree/descendant", false); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("descendant copy returned %v", err)
	}
}

func TestWriteNoReplaceIsAtomicBetweenConcurrentCreators(t *testing.T) {
	r, _ := testRoot(t, Options{})
	const writers = 32
	start := make(chan struct{})
	results := make(chan struct {
		value string
		err   error
	}, writers)
	for index := range writers {
		value := fmt.Sprintf("writer-%02d", index)
		go func() {
			<-start
			_, err := r.Write("winner.txt", strings.NewReader(value), false)
			results <- struct {
				value string
				err   error
			}{value: value, err: err}
		}()
	}
	close(start)
	winner := ""
	for range writers {
		result := <-results
		switch {
		case result.err == nil:
			if winner != "" {
				t.Fatalf("multiple no-replace writers succeeded: %q and %q", winner, result.value)
			}
			winner = result.value
		case errors.Is(result.err, ErrConflict):
		default:
			t.Fatalf("concurrent writer returned %v", result.err)
		}
	}
	if winner == "" {
		t.Fatal("no writer succeeded")
	}
	data, err := r.ReadContent("winner.txt")
	if err != nil || string(data) != winner {
		t.Fatalf("destination = %q, %v; winner = %q", data, err, winner)
	}
}

func TestCopyFailureCleansOnlyOwnedStage(t *testing.T) {
	r, dir := testRoot(t, Options{MaxWalkEntries: 2})
	if err := os.Mkdir(filepath.Join(dir, "source"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source", "a-large"), make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source", "b-limit"), []byte("limit"), 0o600); err != nil {
		t.Fatal(err)
	}
	creatorDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".zenfm-copy-") {
					if err := os.Mkdir(filepath.Join(dir, "destination"), 0o700); err != nil {
						creatorDone <- err
						return
					}
					creatorDone <- os.WriteFile(filepath.Join(dir, "destination", "concurrent.txt"), []byte("keep"), 0o600)
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
		creatorDone <- errors.New("copy stage was not observed")
	}()
	_, copyErr := r.Copy(context.Background(), "source", "destination", false)
	if !errors.Is(copyErr, ErrWalkLimit) {
		t.Fatalf("copy returned %v", copyErr)
	}
	if err := <-creatorDone; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "destination", "concurrent.txt"))
	if err != nil || string(data) != "keep" {
		t.Fatalf("copy cleanup deleted concurrent destination: %q %v", data, err)
	}
}

func TestMoveNoReplaceDoesNotOverwriteConcurrentCreator(t *testing.T) {
	r, dir := testRoot(t, Options{})
	other, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	for index := range 50 {
		source := fmt.Sprintf("source-%d", index)
		destination := fmt.Sprintf("destination-%d", index)
		if _, err := r.Write(source, strings.NewReader("source"), false); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-start
			_, err := r.Move(source, destination, false)
			results <- err
		}()
		go func() {
			<-start
			_, err := other.Write(destination, strings.NewReader("creator"), false)
			results <- err
		}()
		close(start)
		first, second := <-results, <-results
		successes := 0
		for _, err := range []error{first, second} {
			if err == nil {
				successes++
			} else if !errors.Is(err, ErrConflict) {
				t.Fatalf("iteration %d returned %v", index, err)
			}
		}
		if successes != 1 {
			t.Fatalf("iteration %d had %d successful publishers: %v / %v", index, successes, first, second)
		}
	}
}

func TestSymlinkCannotEscapeRoot(t *testing.T) {
	r, dir := testRoot(t, Options{})
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadContent("escape"); err == nil {
		t.Fatal("symlink escaped root")
	}
	listing, err := r.List("/", true)
	if err != nil || len(listing.Entries) != 1 || !listing.Entries[0].Symlink {
		t.Fatalf("symlink was not safely listed: %+v %v", listing, err)
	}
}

func TestOpenRegularResistsSymlinkSwap(t *testing.T) {
	r, dir := testRoot(t, Options{})
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 500 {
			_ = os.Remove(target)
			_ = os.Symlink(outside, target)
			_ = os.Remove(target)
			_ = os.WriteFile(target, []byte("inside"), 0o600)
		}
	}()
	for range 500 {
		data, err := r.ReadContent("target")
		if err == nil && string(data) != "inside" && string(data) != "" {
			t.Fatalf("escaped through swap: %q", data)
		}
	}
	wg.Wait()
}

func TestSpecialFileIsListedButNotOpened(t *testing.T) {
	r, dir := testRoot(t, Options{})
	pipe := filepath.Join(dir, "pipe")
	if err := makeFIFO(pipe); err != nil {
		t.Skipf("FIFO unavailable: %v", err)
	}
	listing, err := r.List("/", true)
	if err != nil || len(listing.Entries) != 1 || listing.Entries[0].Type != "special" {
		t.Fatalf("listing: %+v %v", listing, err)
	}
	if _, err := r.ReadContent("pipe"); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("special file read returned %v", err)
	}
}

func TestOpenRegularDoesNotBlockWhenFileIsSwappedForFIFO(t *testing.T) {
	r, dir := testRoot(t, Options{})
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(dir, "fifo-probe")
	if err := makeFIFO(probe); err != nil {
		t.Skipf("FIFO unavailable: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		for range 2_000 {
			data, err := r.ReadContent("target")
			if err == nil && string(data) != "inside" && len(data) != 0 {
				done <- errors.New("read unexpected data during FIFO swap")
				return
			}
		}
		done <- nil
	}()
	for range 2_000 {
		_ = os.Remove(target)
		_ = makeFIFO(target)
		_ = os.Remove(target)
		_ = os.WriteFile(target, []byte("inside"), 0o600)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("regular-file open blocked after a FIFO swap")
	}
}

func TestWriteLimitIsAtomic(t *testing.T) {
	r, dir := testRoot(t, Options{MaxWriteBytes: 3})
	if _, err := r.Write("file", strings.NewReader("toolarge"), false); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected limit, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial destination exists: %v", err)
	}
}

func TestListAndSearchBoundDirectoryEntries(t *testing.T) {
	r, dir := testRoot(t, Options{MaxWalkEntries: 2})
	for _, name := range []string{"one", "two", "three"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.List("/", true); !errors.Is(err, ErrWalkLimit) {
		t.Fatalf("unbounded listing returned %v", err)
	}
	if _, err := r.Search(context.Background(), "/", "missing", true, 10); !errors.Is(err, ErrWalkLimit) {
		t.Fatalf("unbounded search returned %v", err)
	}
}

func TestRootCanBeListedRepeatedly(t *testing.T) {
	r, _ := testRoot(t, Options{})
	if _, err := r.Mkdir("books"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write("books/file", strings.NewReader("data"), false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.validateComponents(".", false, false); err != nil {
			t.Fatal(err)
		}
		if _, err := r.List("/", true); err != nil {
			t.Fatalf("repeated root listing failed: %v", err)
		}
		if _, err := r.List("/books", true); err != nil {
			t.Fatalf("repeated child listing failed: %v", err)
		}
	}
	if result, err := r.Search(context.Background(), "/", "file", true, 10); err != nil || len(result.Entries) != 1 {
		t.Fatalf("search after repeated listing failed: %+v %v", result, err)
	}
}

func TestSearchSkipsUnreadableChildDirectory(t *testing.T) {
	r, dir := testRoot(t, Options{})
	locked := filepath.Join(dir, "a-locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if err := os.WriteFile(filepath.Join(dir, "z-target.txt"), []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := r.Search(context.Background(), "/", "target", true, 10)
	if err != nil || len(result.Entries) != 1 || result.Entries[0].Name != "z-target.txt" {
		t.Fatalf("search stopped at unreadable child: %+v %v", result, err)
	}
}

func TestUsage(t *testing.T) {
	r, _ := testRoot(t, Options{})
	usage, err := r.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if usage.Total == 0 || usage.Used > usage.Total {
		t.Fatalf("invalid usage: %+v", usage)
	}
}

func TestAdvancedRootListsPseudoFilesystemsWithoutOpeningTheirContent(t *testing.T) {
	r, err := Open("/", Options{MaxWalkEntries: 100})
	if err != nil {
		t.Skipf("literal root unavailable: %v", err)
	}
	defer r.Close()
	listing, err := r.List("/", true)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, entry := range listing.Entries {
		found[entry.Name] = true
	}
	for _, name := range []string{"proc", "sys", "dev"} {
		if !found[name] {
			t.Skipf("host root has no /%s", name)
		}
	}
	if _, err := r.ReadContent("proc/cpuinfo"); !errors.Is(err, ErrPseudoFile) {
		t.Fatalf("pseudo-file content was not blocked: %v", err)
	}
}

func TestAdvancedModeAllowsRegularStateAndCertificateFiles(t *testing.T) {
	r, _ := testRoot(t, Options{})
	r.advanced = true // Safe stand-in for literal / without modifying the host root.
	for name, content := range map[string]string{"zenfm/state.db": "database", "zenfm/cert.pem": "certificate"} {
		if err := r.root.MkdirAll(path.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Write(name, strings.NewReader(content), false); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		got, err := r.ReadContent(name)
		if err != nil || string(got) != content {
			t.Fatalf("read %s: %q %v", name, got, err)
		}
	}
}

func TestAdvancedModeNavigatesConfinedDirectorySymlinks(t *testing.T) {
	r, dir := testRoot(t, Options{})
	realTmp := filepath.Join(dir, "dev", "shm", "var", "tmp")
	if err := os.MkdirAll(realTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTmp, "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../dev/shm/var/tmp", filepath.Join(dir, "tmp")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.List("/tmp", true); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("normal mode followed directory symlink: %v", err)
	}
	r.advanced = true // Safe stand-in for literal / without modifying the host root.

	root, err := r.List("/", true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range root.Entries {
		if entry.Name == "tmp" && (!entry.Directory || !entry.Symlink || entry.Type != "directory") {
			t.Fatalf("directory symlink was not navigable: %+v", entry)
		}
		found = found || entry.Name == "tmp"
	}
	if !found {
		t.Fatal("directory symlink was not listed")
	}
	listing, err := r.List("/tmp", true)
	if err != nil || len(listing.Entries) != 1 || listing.Entries[0].Name != "file" {
		t.Fatalf("list directory symlink: %+v %v", listing, err)
	}
	data, err := r.ReadContent("/tmp/file")
	if err != nil || string(data) != "data" {
		t.Fatalf("read through directory symlink: %q %v", data, err)
	}
	if _, err := r.ReadContent("/escape/secret"); err == nil {
		t.Fatal("advanced directory symlink escaped its descriptor root")
	}
}

func TestNormalModeHidesPrivateStateSubtree(t *testing.T) {
	r, dir := testRoot(t, Options{})
	stateDir := filepath.Join(dir, ".koreader", "settings", "zenfm")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "zenfm.db"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.ExcludeAbsolute(stateDir); err != nil {
		t.Fatal(err)
	}
	listing, err := r.List("/.koreader/settings", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Entries) != 0 {
		t.Fatalf("private state was listed: %+v", listing.Entries)
	}
	if _, err := r.ReadContent("/.koreader/settings/zenfm/zenfm.db"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("private state was readable: %v", err)
	}
	if err := os.Symlink(filepath.Join(".koreader", "settings", "zenfm"), filepath.Join(dir, "state-alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadContent("/state-alias/zenfm.db"); err == nil {
		t.Fatal("private state was readable through an intermediate symlink")
	}
	r.advanced = true
	data, err := r.ReadContent("/.koreader/settings/zenfm/zenfm.db")
	if err != nil || string(data) != "secret" {
		t.Fatalf("advanced state access failed: %q %v", data, err)
	}
}

func TestRestrictedViewCanExcludeEntireRoot(t *testing.T) {
	r, dir := testRoot(t, Options{})
	restricted, err := r.Restricted(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer restricted.Close()
	if _, err := restricted.List("/", true); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restricted root remained visible: %v", err)
	}
	if _, err := r.List("/", true); err != nil {
		t.Fatalf("owner root was affected by restricted view: %v", err)
	}
}

func TestExclusionCanonicalizesSymlinkedAndMissingTargets(t *testing.T) {
	r, dir := testRoot(t, Options{})
	stateDir := filepath.Join(dir, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "state-alias")
	if err := os.Symlink(stateDir, alias); err != nil {
		t.Fatal(err)
	}
	if err := r.ExcludeAbsolute(alias); err != nil {
		t.Fatal(err)
	}
	missingKey := filepath.Join(dir, "custom", "private.key")
	if err := r.ExcludeAbsolute(missingKey); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(missingKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missingKey, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	listing, err := r.List("/", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range listing.Entries {
		if entry.Name == "state" {
			t.Fatal("symlinked state directory was not canonically excluded")
		}
	}
	if _, err := r.ReadContent("custom/private.key"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing-at-registration private key became readable: %v", err)
	}
}

func FuzzNormalize(f *testing.F) {
	for _, seed := range []string{"/", "books/file", "../etc/passwd", "a//b", "a%2fb"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		clean, err := Normalize(value)
		if err == nil && (clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/")) {
			t.Fatalf("unsafe result %q for %q", clean, value)
		}
	})
}
