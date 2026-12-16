package host

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A cluster worker's servers report 'listening' to the primary, on the
// Worker and on cluster, with Node's address shape; a worker exits when
// its primary goes away.
// cluster.fork runs process.execPath, so this builds cmd/noderati.
func TestClusterWorkerListening(t *testing.T) {
	if testing.Short() {
		t.Skip("builds cmd/noderati")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "noderati")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/noderati").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	script := filepath.Join(dir, "cl.js")
	src := `const cluster = require("cluster");
if (cluster.isWorker) {
  const http = require("http"), net = require("net");
  const s = cluster.worker.id === 1 ? http.Server(() => {}) : net.createServer();
  s.listen(0, "127.0.0.1");
} else {
  const seen = [];
  cluster.on("listening", (w, a) => {
    seen.push([w.id, a.addressType, a.address, typeof a.port, "fd" in a, w.state].join(","));
    if (seen.length === 2) {
      seen.sort();
      console.log(seen.join(" "));
      for (const w of Object.values(cluster.workers)) w.kill();
    }
  });
  cluster.fork();
  cluster.fork();
}
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outBytes, err := exec.CommandContext(ctx, bin, script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, outBytes)
	}
	out := string(outBytes)
	want := "1,4,127.0.0.1,number,true,listening 2,4,127.0.0.1,number,true,listening"
	if strings.TrimSpace(out) != want {
		t.Errorf("got %q, want %q", out, want)
	}
}
