package wifi

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"time"

	"root-firmware/pkg/config"
)

type ConnectionSpeedTest struct {
	UploadBps        int64  `cbor:"uploadBps"`
	DownloadBps      int64  `cbor:"downloadBps"`
	AccessPointBSSID string `cbor:"accessPointBSSID"`
}

// RunConnectionSpeedTest tests the connection to the relay
func (w *WiFi) RunConnectionSpeedTest() (*ConnectionSpeedTest, error) {
	relayDomain, _ := config.Get().GetKey("relayDomain")
	return w.runConnectionSpeedTest(fmt.Sprintf("https://%v/speedtest", relayDomain))
}

func (w *WiFi) runConnectionSpeedTest(url string) (*ConnectionSpeedTest, error) {
	client := &http.Client{Timeout: 20 * time.Second} // Per request, the site waits longer than both take for the result

	// Download first, so the upload reuses the connection
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	received, err := io.Copy(io.Discard, resp.Body)
	downloadBps := float64(received*8) / time.Since(start).Seconds()
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("relay returned status %d", resp.StatusCode)
	}

	// Upload as much as the relay sent, so the relay alone decides the test size
	start = time.Now()
	resp, err = client.Post(url, "application/octet-stream", bytes.NewReader(make([]byte, received)))
	if err != nil {
		return nil, err
	}
	uploadBps := float64(received*8) / time.Since(start).Seconds()
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return nil, fmt.Errorf("relay returned status %d", resp.StatusCode)
	}

	return &ConnectionSpeedTest{
		UploadBps:        int64(uploadBps),
		DownloadBps:      int64(downloadBps),
		AccessPointBSSID: w.getActiveAccessPointBSSID(),
	}, nil
}
