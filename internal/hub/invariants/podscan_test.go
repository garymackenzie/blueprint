package invariants

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// scanPodSeeds are Pod bodies scanPod must decode as json.Unmarshal does,
// or give up on.
var scanPodSeeds = []string{
	`{}`, `null`, `[]`, `""`, `1`, ``, ` `, `{"spec":null}`, `{"spec":{}}`, `{"spec":[]}`,
	`{"spec":{"containers":[]}}`, `{"spec":{"containers":null,"initContainers":[null]}}`,
	`{"spec":{"containers":[{"name":"a","securityContext":{"privileged":true}}]}}`,
	`{"spec":{"containers":[{"name":"a","securityContext":{"privileged":null}}]}}`,
	`{"spec":{"containers":[{"name":"a","securityContext":null,"resources":null}]}}`,
	`{"spec":{"containers":[{"resources":{"limits":{"cpu":1,"memory":"1Gi"}}}],"hostPID":"yes"}}`,
	`{"spec":{"containers":[{"resources":{"limits":{}}}]}}`,
	`{"spec":{"containers":[{"resources":{"limits":null}}]}}`,
	`{"spec":{"hostNetwork":true,"hostPID":false,"hostIPC":null}}`,
	// Case, delimiters and escapes in keys.
	`{"SPEC":{"HostNetwork":true,"CONTAINERS":[{"Name":"a","IMAGE":"b","SecurityContext":{"PRIVILEGED":true}}]}}`,
	`{"spec":{"host_network":true,"host-pid":true,"Host_IPC":true}}`,
	`{"\u0073pec":{"hostNetwork":true}}`, `{"spec":{"hostNetwor\u006b":true}}`,
	`{"spec":{"ho\u017ftNetwork":true}}`, `{"spec":{"containers":[{"\u212aey":"v","nam\u0065":"a"}]}}`,
	`{"spec":{"hoſtNetwork":true,"containers":[{"Key":"v"}]}}`,
	// Repeated keys.
	`{"spec":{"hostNetwork":true,"hostNetwork":false}}`, `{"spec":{"hostNetwork":true,"HOSTNETWORK":false}}`,
	`{"spec":{"containers":[{"name":"a"}],"containers":[{"name":"b"}]}}`,
	`{"spec":{"containers":[{"securityContext":{"privileged":true},"securityContext":{}}]}}`,
	`{"spec":{"containers":[{"resources":{"limits":{"cpu":1,"cpu":2}}}]}}`,
	`{"spec":{"x":1,"x":2},"status":{"a":1,"a":2}}`,
	// Escapes and odd bytes in values.
	`{"spec":{"containers":[{"name":"a\"b","image":"x\u002fy"}]}}`,
	`{"spec":{"containers":[{"name":"\ud800","image":"\uDFFF"}]},"status":{"reason":"\ud83d\ude00"}}`,
	"{\"spec\":{\"containers\":[{\"name\":\"\xff\"}]}}", "{\"status\":{\"reason\":\"caf\xc3\xa9\"}}",
	"{\"status\":{\"reason\":\"a\tb\"}}", `{"status":{"reason":"\x"}}`, `{"status":{"reason":"\u12"}}`,
	// Wrong types.
	`{"spec":{"containers":{}}}`, `{"spec":{"containers":[1]}}`, `{"spec":{"containers":[{"name":1}]}}`,
	`{"spec":{"containers":[{"securityContext":{"privileged":"true"}}]}}`, `{"spec":{"containers":[{"resources":{"limits":[]}}]}}`,
	`{"spec":{"hostNetwork":0}}`, `{"spec":"x"}`, `{"spec":{"containers":[{"resources":"x"}]}}`,
	// Numbers, literals, whitespace and structure.
	`{"status":{"n":[0,-0,1.5,-2e10,3E+2,4e-1]}}`, `{"status":{"n":01}}`, `{"status":{"n":1.}}`, `{"status":{"n":-}}`,
	`{"status":{"n":.5}}`, `{"status":{"n":1e}}`, `{"status":{"b":tru}}`, `{"status":{"b":nulll}}`,
	" \r\n\t{ \"spec\" : { \"hostPID\" : true , \"containers\" : [ { \"name\" : \"a\" } ] } } \n",
	`{"spec":{}} x`, `{"spec":{}}}`, `{"spec":{},}`, `{"spec":{"containers":[{},]}}`, `{"spec" {}}`, `{spec:{}}`,
	`{"spec":{"containers":[` + strings.Repeat(`[`, 70) + strings.Repeat(`]`, 70) + `]}}`,
	`{"status":` + strings.Repeat(`{"a":`, 70) + `1` + strings.Repeat(`}`, 70) + `}`,
}

// FuzzScanPod holds scanPod to json.Unmarshal: whenever it decodes a body
// rather than giving up, json.Unmarshal accepts the body too and decodes
// the same podBody. So the Pod rules give the verdicts they would give
// decoding every body with json.Unmarshal.
func FuzzScanPod(f *testing.F) {
	for _, s := range scanPodSeeds {
		f.Add(s)
	}
	for i := range 3 {
		f.Add(string(benchPod(i)))
	}
	f.Fuzz(func(t *testing.T, body string) {
		got, ok := scanPod([]byte(body))
		if !ok {
			return
		}
		var want podBody
		if err := json.Unmarshal([]byte(body), &want); err != nil {
			t.Fatalf("scanPod decoded a body json.Unmarshal rejects (%v): %q", err, body)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("scanPod(%q) (-json.Unmarshal +scanPod):\n%s", body, diff)
		}
	})
}

// TestScanPodDecodesAgentBodies checks the bodies agents send take the
// fast path, compact or spaced as Postgres jsonb prints them, and the
// cases it must not give up on; a body falling back to json.Unmarshal is
// still right, only slow.
func TestScanPodDecodesAgentBodies(t *testing.T) {
	t.Parallel()
	spaced := func(raw json.RawMessage) string {
		var buf bytes.Buffer
		if err := json.Indent(&buf, raw, "", " "); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	for name, body := range map[string]string{
		"compact":   string(benchPod(1)),
		"spaced":    spaced(benchPod(2)),
		"null":      `null`,
		"no spec":   `{"metadata":{"name":"x"}}`,
		"key case":  `{"Spec":{"HOSTPID":true,"containers":[{"Name":"a"}]}}`,
		"nulls":     `{"spec":{"hostNetwork":null,"containers":[null,{"securityContext":null,"resources":{"limits":null}}]}}`,
		"escapes":   `{"spec":{"containers":[{"name":"a","env":[{"name":"MSG","value":"say \"hi\"\n\u00e9"}]}]}}`,
		"non-ASCII": `{"spec":{"containers":[{"name":"a","image":"b"}]},"status":{"reason":"café"}}`,
		"numbers":   `{"spec":{"containers":[{"ports":[{"containerPort":8080}],"resources":{"limits":{"cpu":0.5,"memory":1e9}}}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := scanPod([]byte(body))
			if !ok {
				t.Fatalf("scanPod gave up on %s", body)
			}
			var want podBody
			if err := json.Unmarshal([]byte(body), &want); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("(-json.Unmarshal +scanPod):\n%s", diff)
			}
		})
	}
}

// TestDecodePodFallsBack checks a body scanPod gives up on still gets
// json.Unmarshal's verdict: decoded when it is valid, malformed when not.
func TestDecodePodFallsBack(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		body      string
		wantOK    bool
		wantNames []string
	}{
		{`{"spec":{"containers":[{"name":"a\u0062"}]}}`, true, []string{"ab"}},
		{`{"spec":{"containers":[{"name":"a"}],"containers":[{"name":"b"}]}}`, true, []string{"b"}},
		{`{"spec":{"hostPID":"yes","containers":[{"name":"a"}]}}`, false, nil},
		{`{"spec":{"containers":[{"name":"a"}]}`, false, nil},
	} {
		if _, ok := scanPod([]byte(tt.body)); ok {
			t.Errorf("scanPod decoded %s; want it to give up", tt.body)
		}
		var o Outcome
		p, ok := decodePod(Object{Agent: clusterAgent, Kind: "Pod", Name: "x", Body: json.RawMessage(tt.body)}, &o)
		if ok != tt.wantOK || (len(o.unknowns) > 0) == tt.wantOK {
			t.Errorf("decodePod(%s): ok %v with %d unknowns; want ok %v", tt.body, ok, len(o.unknowns), tt.wantOK)
		}
		if !ok {
			continue // json.Unmarshal fills in what it could; the rules don't look
		}
		var names []string
		for _, c := range p.Spec.Containers {
			names = append(names, c.Name)
		}
		if diff := cmp.Diff(tt.wantNames, names); diff != "" {
			t.Errorf("decodePod(%s) names (-want +got):\n%s", tt.body, diff)
		}
	}
}
