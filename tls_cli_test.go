package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chenchaoyi/hammer/profile"
)

func TestTLS_InsecureAndCustomCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("secure-ok"))
	}))
	defer srv.Close()

	prof, err := profile.SingleCall("GET", srv.URL, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default strict TLS must reject self-signed cert and classify as netErrTLS.
	cStrict, err := newCounterWithOptions(prof, 5*time.Second, time.Second, transportOptions{}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cStrict.quiet = true
	cStrict.hammer(context.Background())
	cStrict.Close()
	if cStrict.errCount.Load() != 1 || cStrict.netErrCounts[netErrTLS].Load() != 1 {
		t.Fatalf("expected 1 TLS error on strict self-signed cert, got err=%d tls=%d",
			cStrict.errCount.Load(), cStrict.netErrCounts[netErrTLS].Load())
	}

	// 2. -insecure succeeds and records TLS handshake timing via httptrace.
	prof2, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	cInsec, err := newCounterWithOptions(prof2, 5*time.Second, time.Second, transportOptions{
		insecureTLS: true,
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cInsec.quiet = true
	cInsec.hammer(context.Background())
	rep := cInsec.buildJSONReport(time.Now().Add(-time.Second), time.Now(), 1, "tls")
	cInsec.Close()
	if rep.Received != 1 || rep.Errors != 0 {
		t.Fatalf("insecure TLS failed: recv=%d err=%d", rep.Received, rep.Errors)
	}
	if rep.TimingMs == nil || rep.TimingMs.TLSAvgMs <= 0 {
		t.Fatalf("expected positive tls_avg_ms from httptrace, got %+v", rep.TimingMs)
	}

	// 3. Custom -cacert PEM trusts the test server without -insecure.
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	prof3, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	cCA, err := newCounterWithOptions(prof3, 5*time.Second, time.Second, transportOptions{
		caCertFile: caFile,
	}, false, nil)
	if err != nil {
		t.Fatalf("newCounterWithOptions(-cacert): %v", err)
	}
	cCA.quiet = true
	cCA.hammer(context.Background())
	cCA.Close()
	if cCA.recvCount.Load() != 1 || cCA.errCount.Load() != 0 {
		t.Fatalf("-cacert request failed: recv=%d err=%d", cCA.recvCount.Load(), cCA.errCount.Load())
	}

	// 4. Invalid PEM file is rejected cleanly.
	badCA := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badCA, []byte("not a pem"), 0o600)
	if _, err := buildTransport(transportOptions{caCertFile: badCA}); err == nil {
		t.Fatal("expected invalid -cacert PEM to fail")
	}
}

func generateTestPKI(t *testing.T) (caPEM, serverCertPEM, serverKeyPEM, clientCertPEM, clientKeyPEM []byte) {
	t.Helper()
	now := time.Now()

	// CA key & self-signed cert.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hammer-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	signLeaf := func(serial int64, cn string, extUsage x509.ExtKeyUsage, ips []net.IP) ([]byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
			IPAddresses:  ips,
			DNSNames:     []string{"localhost"},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}

	serverCertPEM, serverKeyPEM = signLeaf(2, "localhost", x509.ExtKeyUsageServerAuth,
		[]net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")})
	clientCertPEM, clientKeyPEM = signLeaf(3, "hammer-client", x509.ExtKeyUsageClientAuth, nil)
	return
}

func TestTLS_MutualTLSAndHTTP2VsHTTP1(t *testing.T) {
	caPEM, srvCertPEM, srvKeyPEM, cliCertPEM, cliKeyPEM := generateTestPKI(t)

	srvCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	var seenProtoMajor atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenProtoMajor.Store(int32(r.ProtoMajor))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("mtls-ok"))
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	cliCertFile := filepath.Join(dir, "client.pem")
	cliKeyFile := filepath.Join(dir, "client.key")
	_ = os.WriteFile(caFile, caPEM, 0o600)
	_ = os.WriteFile(cliCertFile, cliCertPEM, 0o600)
	_ = os.WriteFile(cliKeyFile, cliKeyPEM, 0o600)

	// Missing -key when -cert is provided must fail validation.
	if _, err := buildTransport(transportOptions{certFile: cliCertFile}); err == nil {
		t.Fatal("expected error when -cert is set without -key")
	}

	// 1. Without client cert, mTLS server rejects handshake.
	profNoCert, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	cNoCert, err := newCounterWithOptions(profNoCert, 5*time.Second, time.Second, transportOptions{
		caCertFile: caFile,
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	cNoCert.quiet = true
	cNoCert.hammer(context.Background())
	cNoCert.Close()
	if cNoCert.errCount.Load() != 1 || cNoCert.recvCount.Load() != 0 {
		t.Fatalf("expected mTLS rejection without client cert, got recv=%d err=%d",
			cNoCert.recvCount.Load(), cNoCert.errCount.Load())
	}

	// 2. With mTLS client cert + CA, succeeds over HTTP/2 by default.
	profH2, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	cH2, err := newCounterWithOptions(profH2, 5*time.Second, time.Second, transportOptions{
		caCertFile: caFile,
		certFile:   cliCertFile,
		keyFile:    cliKeyFile,
	}, false, nil)
	if err != nil {
		t.Fatalf("mTLS H2 counter: %v", err)
	}
	cH2.quiet = true
	cH2.hammer(context.Background())
	cH2.Close()
	if cH2.recvCount.Load() != 1 || seenProtoMajor.Load() != 2 {
		t.Fatalf("expected mTLS HTTP/2 success, got recv=%d protoMajor=%d",
			cH2.recvCount.Load(), seenProtoMajor.Load())
	}

	// 3. With -http1, forces HTTP/1.1 even against an HTTP/2-capable TLS server.
	seenProtoMajor.Store(0)
	profH1, _ := profile.SingleCall("GET", srv.URL, "", "", nil)
	cH1, err := newCounterWithOptions(profH1, 5*time.Second, time.Second, transportOptions{
		caCertFile: caFile,
		certFile:   cliCertFile,
		keyFile:    cliKeyFile,
		http1Only:  true,
	}, false, nil)
	if err != nil {
		t.Fatalf("mTLS H1 counter: %v", err)
	}
	cH1.quiet = true
	cH1.hammer(context.Background())
	cH1.Close()
	if cH1.recvCount.Load() != 1 || seenProtoMajor.Load() != 1 {
		t.Fatalf("expected mTLS HTTP/1.1 with -http1, got recv=%d protoMajor=%d",
			cH1.recvCount.Load(), seenProtoMajor.Load())
	}
}

func TestCLI_BlackBoxBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping black-box binary build in -short mode")
	}

	binName := "hammer"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	runBin := func(stdin string, args ...string) (int, string, string) {
		cmd := exec.Command(binPath, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec %v: %v", args, err)
			}
		}
		return code, stdout.String(), stderr.String()
	}

	// 1. Subcommand exit codes: version / help / bad flag / missing profile.
	if code, out, _ := runBin("", "version"); code != exitOK || !strings.Contains(out, "hammer ") {
		t.Fatalf("version: code=%d out=%q", code, out)
	}
	if code, _, _ := runBin("", "help"); code != exitOK {
		t.Fatalf("help: code=%d", code)
	}
	for _, topic := range []string{"probe", "compare", "from-curl", "selftest", "update", "completion", "version"} {
		if code, out, errOut := runBin("", "help", topic); code != exitOK || (out == "" && errOut == "") {
			t.Fatalf("help %s: code=%d out=%q err=%q", topic, code, out, errOut)
		}
	}
	if code, _, _ := runBin("", "help", "nonexistent-subcmd"); code != exitUsage {
		t.Fatalf("help unknown: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "-unknown-flag-xyz"); code != exitUsage {
		t.Fatalf("bad flag: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "-url", "http://127.0.0.1", "-max-error-rate", "NaN"); code != exitUsage {
		t.Fatalf("NaN -max-error-rate: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "probe", "-url", "http://127.0.0.1", "-max-error-rate", "NaN"); code != exitUsage {
		t.Fatalf("probe NaN -max-error-rate: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "update", "-mirror", "invalid-mirror"); code != exitUsage {
		t.Fatalf("update bad mirror: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "update", "extra-arg"); code != exitUsage {
		t.Fatalf("update positional arg: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "selftest", "extra-arg"); code != exitUsage {
		t.Fatalf("selftest positional arg: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runBin("", "-profile", filepath.Join(t.TempDir(), "missing.json")); code != exitSetup {
		t.Fatalf("missing profile: code=%d, want %d", code, exitSetup)
	}

	// 2. selftest -output json must exit 0 with strictly valid JSON on stdout.
	{
		code, stdout, stderr := runBin("", "selftest", "-output", "json")
		if code != exitOK {
			t.Fatalf("selftest failed (code=%d): stderr=%s\nstdout=%s", code, stderr, stdout)
		}
		var st struct {
			Passed bool `json:"passed"`
			Total  int  `json:"total"`
			Failed int  `json:"failed"`
		}
		if err := json.Unmarshal([]byte(stdout), &st); err != nil || !st.Passed || st.Failed != 0 || st.Total < 11 {
			t.Fatalf("selftest JSON invalid: err=%v st=%+v", err, st)
		}
	}

	// 3. Stream separation contract: -output json WITHOUT -quiet keeps stdout pure JSON.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/err":
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow":
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer srv.Close()

	{
		code, stdout, stderr := runBin("", "-url", srv.URL+"/ok", "-rps", "100", "-n", "10",
			"-expect-json", "code=0", "-output", "json")
		if code != exitOK {
			t.Fatalf("run -output json: code=%d stderr=%s", code, stderr)
		}
		var rep JSONReport
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
			t.Fatalf("stdout leaked non-JSON when not -quiet: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
		}
		if rep.Sent != 10 || rep.Received != 10 || rep.Errors != 0 {
			t.Fatalf("unexpected report: sent=%d recv=%d err=%d", rep.Sent, rep.Received, rep.Errors)
		}
		if strings.TrimSpace(stderr) == "" {
			t.Fatalf("expected progress/info logs on stderr when -quiet is not set")
		}
	}

	// 3b. Root -json shorthand alias matches -output json (for both live run and -dry-run).
	{
		code, stdout, stderr := runBin("", "-url", srv.URL+"/ok", "-rps", "100", "-n", "5", "-json", "-quiet")
		if code != exitOK {
			t.Fatalf("run -json: code=%d stderr=%s", code, stderr)
		}
		var rep JSONReport
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil || rep.Received != 5 {
			t.Fatalf("root -json output invalid: err=%v recv=%d stdout=%s", err, rep.Received, stdout)
		}
		code2, dryOut, dryErr := runBin("", "-url", srv.URL+"/ok", "-dry-run", "-json")
		if code2 != exitOK {
			t.Fatalf("-dry-run -json: code=%d stderr=%s", code2, dryErr)
		}
		var dry struct {
			DryRun bool `json:"dry_run"`
		}
		if err := json.Unmarshal([]byte(dryOut), &dry); err != nil || !dry.DryRun {
			t.Fatalf("-dry-run -json invalid: err=%v out=%s", err, dryOut)
		}
	}

	// 4. SLO violation exits 1.
	{
		code, stdout, _ := runBin("", "-url", srv.URL+"/err", "-rps", "100", "-n", "5",
			"-max-error-rate", "0", "-output", "json", "-quiet")
		if code != exitChecks {
			t.Fatalf("SLO failure exit=%d, want %d", code, exitChecks)
		}
		var rep JSONReport
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil || rep.Checks == nil || rep.Checks.Passed {
			t.Fatalf("invalid SLO failure report: err=%v checks=%+v", err, rep.Checks)
		}
	}

	// 5. Pipeline composition: from-curl | hammer -profile - -dry-run -output json.
	{
		code1, profJSON, stderr1 := runBin(`curl -X POST 'https://api.example.com/v1/items' -H 'X-Test: 1' -d '{"a":1}'`, "from-curl")
		if code1 != exitOK {
			t.Fatalf("from-curl failed: code=%d stderr=%s", code1, stderr1)
		}
		code2, dryJSON, stderr2 := runBin(profJSON, "-profile", "-", "-dry-run", "-output", "json")
		if code2 != exitOK {
			t.Fatalf("dry-run piped from from-curl failed: code=%d stderr=%s", code2, stderr2)
		}
		var dry struct {
			DryRun bool `json:"dry_run"`
			Calls  int  `json:"calls"`
		}
		if err := json.Unmarshal([]byte(dryJSON), &dry); err != nil || !dry.DryRun || dry.Calls != 1 {
			t.Fatalf("unexpected dry-run JSON: err=%v dry=%+v", err, dry)
		}
	}

	// 6. Real SIGINT graceful shutdown on Unix.
	if runtime.GOOS != "windows" {
		cmd := exec.Command(binPath, "-url", srv.URL+"/slow", "-rps", "20", "-duration", "10s",
			"-output", "json", "-quiet")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start hammer for SIGINT test: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("SIGINT exit error: %v\nstderr=%s", err, stderr.String())
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("hammer did not exit promptly on SIGINT")
		}
		var rep JSONReport
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("SIGINT stdout not valid JSON: %v\nstdout=%s", err, stdout.String())
		}
		if rep.Sent != rep.Received+rep.Errors+rep.Canceled {
			t.Fatalf("SIGINT accounting broken: sent=%d recv=%d err=%d canceled=%d",
				rep.Sent, rep.Received, rep.Errors, rep.Canceled)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.00 KiB"},
		{1536, "1.50 KiB"},
		{2 * 1024 * 1024, "2.00 MiB"},
		{3 * 1024 * 1024 * 1024, "3.00 GiB"},
	}
	for _, tc := range cases {
		if got := formatBytes(tc.in); got != tc.want {
			t.Errorf("formatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
