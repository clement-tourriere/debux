package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clement-tourriere/debux/internal/runtime"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
)

// Serve running pods in descending name order. Honor the requested page size
// so the benchmarks include real client-go pagination, decoding and throttling.
func podDiscoveryFixture(t testing.TB, count int) (string, *atomic.Int64) {
	t.Helper()
	items := make([]string, count)
	for i := range items {
		items[i] = fmt.Sprintf(`{"metadata":{"namespace":"gim","name":"worker-%04d"}}`, count-i)
	}
	var lists atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/gim/pods/missing" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
			return
		}
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/gim/pods" ||
			q.Get("fieldSelector") != "status.phase=Running" || err != nil || limit <= 0 {
			t.Errorf("unexpected list request: %s %s", r.Method, r.URL)
			http.Error(w, "bad list", http.StatusBadRequest)
			return
		}
		start := 0
		if token := q.Get("continue"); token != "" {
			start, err = strconv.Atoi(token)
			if err != nil || start <= 0 || start >= count {
				http.Error(w, "bad token", http.StatusBadRequest)
				return
			}
		}
		end := min(start+limit, count)
		next := ""
		if end < count {
			next = strconv.Itoa(end)
		}
		lists.Add(1)
		fmt.Fprintf(w, `{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"continue":%q},"items":[%s]}`, next, strings.Join(items[start:end], ","))
	}))
	t.Cleanup(server.Close)
	return writeCompletionKubeconfigWithServer(t, server.URL), &lists
}

func BenchmarkPodDiscovery(b *testing.B) {
	for _, tc := range []struct {
		name, query string
		count, want int
		limited     bool
	}{
		{"small", "", 25, 25, false},
		{"picker", "", 5000, 500, true},
		{"miss", "missing", 5000, 0, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			config, lists := podDiscoveryFixture(b, tc.count)
			b.ReportAllocs()
			for b.Loop() {
				pods, limited, err := runtime.KubernetesFindPodsLimited(b.Context(), config, "", "gim", tc.query)
				if err != nil || len(pods) != tc.want || limited != tc.limited {
					b.Fatalf("got %d pods, limited=%v, err=%v", len(pods), limited, err)
				}
			}
			b.ReportMetric(float64(lists.Load())/float64(b.N), "lists/op")
		})
	}
}

// Use a prebuilt CLI to include process startup and package initialization
// without timing compilation. The fixture isolates HOME and kubeconfig.
func BenchmarkCLI(b *testing.B) {
	binary := os.Getenv("DEBUX_BENCH_BINARY")
	if binary == "" {
		b.Skip("set DEBUX_BENCH_BINARY to an absolute path to the debux executable")
	}
	home := b.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		b.Setenv(key, home)
	}
	b.Setenv("DEBUX_CONFIG", filepath.Join(home, "config.yaml"))
	b.Setenv("DOCKER_HOST", "unix://"+filepath.Join(home, "docker.sock"))
	b.Setenv("KUBERNETES_SERVICE_HOST", "")
	config, lists := podDiscoveryFixture(b, 5000)
	b.Setenv("KUBECONFIG", config)
	for _, tc := range []struct{ name, arg string }{
		{"version", "--version"},
		{"help", "--help"},
		{"pod-miss", "k8s://gim/missing"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			before := lists.Load()
			for b.Loop() {
				out, err := exec.CommandContext(b.Context(), binary, tc.arg).CombinedOutput()
				if tc.arg == "k8s://gim/missing" {
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(out, []byte("no running pods matched that substring in the first scanned results")) {
						b.Fatalf("unexpected lookup result: %v: %s", err, out)
					}
				} else if err != nil || !bytes.Contains(out, []byte("debux")) {
					b.Fatalf("%s: %v: %s", tc.arg, err, out)
				}
			}
			b.ReportMetric(float64(lists.Load()-before)/float64(b.N), "lists/op")
		})
	}
}

func TestPodDiscoveryLimitsAndOrder(t *testing.T) {
	config, lists := podDiscoveryFixture(t, 2501)
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"502", []string{"worker-1502", "worker-0502"}},
		{"  GIM/WORKER-0002 ", []string{"worker-0002"}},
		{"0001", nil}, // just beyond the 2,500-pod scan cap
	} {
		pods, limited, err := runtime.KubernetesFindPodsLimited(t.Context(), config, "", "gim", tc.query)
		if err != nil || !limited || len(pods) != len(tc.want) {
			t.Fatalf("query %q: got %d pods, limited=%v, err=%v", tc.query, len(pods), limited, err)
		}
		if got := lists.Swap(0); got != 5 {
			t.Errorf("query %q: got %d lists, want five pages of 500", tc.query, got)
		}
		for i, name := range tc.want {
			if pods[i].Name != name || pods[i].Namespace != "gim" || pods[i].Status != "Running" {
				t.Fatalf("pod %d: %+v, want %s", i, pods[i], name)
			}
		}
	}
}

func TestPodDiscoveryResultCap(t *testing.T) {
	config, lists := podDiscoveryFixture(t, 500)
	for _, limit := range []int{50, 300, 500, 501} {
		pods, limited, err := runtime.KubernetesBrowsePods(t.Context(), config, "", "gim", "", limit)
		want := min(500, limit)
		if err != nil || limited != (limit <= 500) || len(pods) != want {
			t.Fatalf("limit %d: got %d pods, limited=%v, err=%v", limit, len(pods), limited, err)
		}
		if pods[0].Name != "worker-0500" || pods[want-1].Name != fmt.Sprintf("worker-%04d", 501-want) {
			t.Errorf("limit %d: unexpected order %s ... %s", limit, pods[0].Name, pods[want-1].Name)
		}
		if got := lists.Swap(0); got != 1 {
			t.Errorf("limit %d: got %d lists, want one", limit, got)
		}
	}
}

func TestPodDiscoveryInterruptedPage(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelRequest), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("continue") {
				case "":
					fmt.Fprint(w, `{"apiVersion":"meta.k8s.io/v1","kind":"PartialObjectMetadataList","metadata":{"continue":"opaque-token"},"items":[{"metadata":{"name":"first","namespace":"gim"}}]}`)
					return
				case "opaque-token":
					// A short page with a continuation token must still be followed.
				default:
					t.Errorf("wrong continuation: %s", r.URL)
					http.Error(w, "bad token", http.StatusBadRequest)
					return
				}
				if cancelRequest {
					cancel()
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
						t.Error("cancellation did not reach the server")
					}
					return
				}
				w.WriteHeader(http.StatusGone)
				fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","message":"expired token","code":410}`)
			}))
			defer server.Close()
			config := writeCompletionKubeconfigWithServer(t, server.URL)
			pods, limited, err := runtime.KubernetesFindPodsLimited(ctx, config, "", "gim", "")
			if pods != nil || limited || err == nil || !strings.HasPrefix(err.Error(), "listing pods: ") {
				t.Fatalf("got pods=%v, limited=%v, err=%v", pods, limited, err)
			}
			if cancelRequest && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
			if !cancelRequest && !k8serrors.IsResourceExpired(err) {
				t.Fatalf("lost expired-token error: %v", err)
			}
		})
	}
}
