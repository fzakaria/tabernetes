package agent

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fzakaria/tabernetes/internal/kube"
)

// The Service the tests expose, and the port the Service listens on.
const (
	testApp         = "counter"
	testServicePort = 8000
)

// podOn puts a running pod on a node of the agent's, with the labels
// the test's Service selects and the address a stand-in for the pod's
// program listens on.
func podOn(agent *Agent, nodeName, podName, ip string) {
	node := agent.nodes[nodeName]
	if node == nil {
		node = &Node{Name: nodeName}
		agent.nodes[nodeName] = node
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default",
		Name:      podName,
		UID:       types.UID(podName),
		Labels:    map[string]string{"app": "web"},
	}}
	running := &run{pod: pod, node: node, id: podName}
	running.show(ip, true, 0)
	agent.runs[pod.UID] = running
}

// TestAskOneNode checks that a request for an exposed Service's pod on
// one node reaches that node's pod and no other, and that a node
// without such a pod is answered with an error and not with another
// node's pod: by putting a stand-in for a pod's program behind the
// Service on one node, and asking for that node and for another.
func TestAskOneNode(t *testing.T) {
	// The pod's program, which says what was asked of it.
	program := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("answered " + r.URL.Path))
	}))
	defer program.Close()
	host, portText, err := net.SplitHostPort(program.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	agent := testAgent(t, func(config *Config) {
		config.Exposed = map[string]Exposed{testApp: {Namespace: "default", Service: "web", Port: testServicePort}}
	})
	agent.services = []kube.Service{{
		Namespace: "default",
		Name:      "web",
		ClusterIP: "192.0.2.1",
		Ports:     []int32{testServicePort},
		Targets:   map[int32]int32{testServicePort: int32(port)},
		Selector:  map[string]string{"app": "web"},
	}}
	podOn(agent, "pixel-1", "web-1", host)

	mux := http.NewServeMux()
	mux.HandleFunc(pathNodeApps, agent.serveNodeApp)

	// The node with the pod answers, with the rest of the path.
	response := get(mux, "/nodes/pixel-1/apps/"+testApp+"/tally", nil)
	if response.Code != http.StatusOK || response.Body.String() != "answered /tally" {
		t.Errorf("the node's pod: %d %q", response.Code, response.Body.String())
	}

	// A node without a pod of the Service has nothing to answer with.
	response = get(mux, "/nodes/pixel-2/apps/"+testApp+"/", nil)
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "answered") {
		t.Errorf("a node without the pod: %d %q", response.Code, response.Body.String())
	}

	// A Service the agent does not expose is not found on any node.
	response = get(mux, "/nodes/pixel-1/apps/redis/", nil)
	if response.Code != http.StatusNotFound {
		t.Errorf("a Service that is not exposed: %d", response.Code)
	}
}

// podProgram exposes the test's Service on an agent with one node,
// pixel-1, whose pod's program is the handler, and returns where a
// visitor asks that pod.
func podProgram(t *testing.T, handler http.HandlerFunc) *http.ServeMux {
	t.Helper()
	program := httptest.NewServer(handler)
	t.Cleanup(program.Close)
	host, portText, err := net.SplitHostPort(program.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	agent := testAgent(t, func(config *Config) {
		config.Exposed = map[string]Exposed{testApp: {Namespace: "default", Service: "web", Port: testServicePort}}
	})
	agent.services = []kube.Service{{
		Namespace: "default",
		Name:      "web",
		ClusterIP: "192.0.2.1",
		Ports:     []int32{testServicePort},
		Targets:   map[int32]int32{testServicePort: int32(port)},
		Selector:  map[string]string{"app": "web"},
	}}
	podOn(agent, "pixel-1", "web-1", host)

	mux := http.NewServeMux()
	mux.HandleFunc(pathNodeApps, agent.serveNodeApp)
	return mux
}

// TestAskKeepsThePodsHeadersFromTheVisitor checks that a pod cannot
// act as the site in a visitor's browser: by having a pod's program
// answer with a page of script and with the headers that would set a
// cookie, send the browser elsewhere, widen a service worker's reach
// and empty the site's storage, and reading what the visitor is sent.
func TestAskKeepsThePodsHeadersFromTheVisitor(t *testing.T) {
	const page = "<script>alert(1)</script>"
	mux := podProgram(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Set-Cookie", "who=pod")
		w.Header().Set("Location", "https://example.com/")
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Clear-Site-Data", `"*"`)
		w.Header().Set("Refresh", "0; url=https://example.com/")
		w.WriteHeader(http.StatusFound)
		w.Write([]byte(page))
	})

	response := get(mux, "/nodes/pixel-1/apps/"+testApp+"/json", nil)

	// The pod's words arrive, as text a browser shows and does not run.
	if response.Body.String() != page {
		t.Errorf("the body: %q", response.Body.String())
	}
	if kind := response.Header().Get("Content-Type"); kind != answerText {
		t.Errorf("the page of script is sent as %q, want %q", kind, answerText)
	}
	if sniff := response.Header().Get("X-Content-Type-Options"); sniff != "nosniff" {
		t.Errorf("X-Content-Type-Options is %q", sniff)
	}
	if policy := response.Header().Get("Content-Security-Policy"); policy != answerPolicy {
		t.Errorf("Content-Security-Policy is %q", policy)
	}

	// None of the pod's other headers arrive.
	for _, name := range []string{"Set-Cookie", "Location", "Service-Worker-Allowed", "Clear-Site-Data", "Refresh"} {
		if value := response.Header().Get(name); value != "" {
			t.Errorf("the pod's %s reached the visitor: %q", name, value)
		}
	}
}

// TestAskSendsJSONAsJSON checks that a pod's honest answer keeps its
// kind, whatever parameters the pod gave the kind: by having a pod's
// program answer with JSON and reading the visitor's Content-Type.
func TestAskSendsJSONAsJSON(t *testing.T) {
	mux := podProgram(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "Application/JSON; charset=utf-8")
		w.Write([]byte(`{"visit": 1}`))
	})

	response := get(mux, "/nodes/pixel-1/apps/"+testApp+"/json", nil)
	if response.Code != http.StatusOK || response.Body.String() != `{"visit": 1}` {
		t.Errorf("the answer: %d %q", response.Code, response.Body.String())
	}
	if kind := response.Header().Get("Content-Type"); kind != answerJSON {
		t.Errorf("JSON is sent as %q, want %q", kind, answerJSON)
	}
}

// TestAskRefusesALongAnswer checks that a pod cannot send a visitor
// more than an answer's most through the machine: by having a pod's
// program answer with more, once with the length announced and once
// without, and reading how much the visitor is sent.
func TestAskRefusesALongAnswer(t *testing.T) {
	long := strings.Repeat("a", answerMost+1)

	// A pod that says how long the answer is, is not passed on at all.
	announced := podProgram(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(long)))
		w.Write([]byte(long))
	})
	response := get(announced, "/nodes/pixel-1/apps/"+testApp+"/json", nil)
	if response.Code != http.StatusBadGateway {
		t.Errorf("an answer announced as too long: %d with %d bytes", response.Code, response.Body.Len())
	}

	// A pod that does not say is cut off at the most.
	unannounced := podProgram(t, func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		w.Write([]byte(long))
	})
	response = get(unannounced, "/nodes/pixel-1/apps/"+testApp+"/json", nil)
	if response.Body.Len() > answerMost {
		t.Errorf("an answer of unannounced length: %d bytes reached the visitor, the most is %d", response.Body.Len(), answerMost)
	}
}
