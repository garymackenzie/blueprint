package observe

import "testing"

// BenchmarkLogRedactor: typical log lines, a few naming credentials.
func BenchmarkLogRedactor(b *testing.B) {
	lines := []string{
		`2026-12-01T10:00:00.123Z INFO  http request method=GET path=/api/v1/orders status=200 duration=3.2ms`,
		`{"level":"info","ts":1733047200.1,"msg":"reconciled","controller":"deployment","namespace":"shop","name":"web"}`,
		`I1201 10:00:00.000000       1 leaderelection.go:258] successfully acquired lease kube-system/kube-scheduler`,
		`{"level":"debug","msg":"login","user":"ana","sessionId":"0123456789abcdef","token":"abc.def.ghi"}`,
		`connecting to postgres://app:s3cr3t@db.shop.svc:5432/orders?sslmode=require`,
	}
	b.ReportAllocs()
	var r LogRedactor
	for i := 0; b.Loop(); i++ {
		r.Line(lines[i%len(lines)])
	}
}
