package evalgate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadReceiptsNamesInvalidFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "receipts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipts", "truncated-receipt.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, _, reasons := readReceipts(root)
	if len(reasons) != 1 || !strings.Contains(reasons[0].Message, "truncated-receipt.json") {
		t.Fatalf("reasons = %+v, want one naming truncated-receipt.json", reasons)
	}
}
