package wifi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRunConnectionSpeedTest(t *testing.T) {
	const relayTestBytes = 512 * 1024
	var uploaded int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			uploaded, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Write(make([]byte, relayTestBytes))
	}))
	defer server.Close()

	result, err := (&WiFi{}).runConnectionSpeedTest(server.URL)
	if err != nil {
		t.Fatalf("runConnectionSpeedTest() error = %v", err)
	}
	if uploaded != relayTestBytes {
		t.Errorf("uploaded %d bytes, want %d (as many as the relay sent)", uploaded, relayTestBytes)
	}
	if result.UploadBps <= 0 || result.DownloadBps <= 0 {
		t.Errorf("runConnectionSpeedTest() = %+v, want speeds", result)
	}
}

func TestRunConnectionSpeedTest_RelayWithoutEndpoint(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	if _, err := (&WiFi{}).runConnectionSpeedTest(server.URL); err == nil {
		t.Error("runConnectionSpeedTest() error = nil, want error for 404")
	}
}
