package relaycomm

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"sync/atomic"
	"time"

	rootproto "github.com/rootprivacy/root-e2ee-protocol/go-server"

	"root-firmware/pkg/config"
	"root-firmware/pkg/globals"
)

// decryptFileToReader decrypts a file and returns a reader for the plaintext content
func decryptFileToReader(filePath string, key []byte) (io.Reader, int64, error) {
	session, err := rootproto.SessionFromKeyAES256GCM(key)
	if err != nil {
		return nil, 0, err
	}

	ciphertext, err := os.ReadFile(filePath)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read file: %w", err)
	}

	plaintext, err := session.Decrypt(ciphertext, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to decrypt: %w", err)
	}

	return bytes.NewReader(plaintext), int64(len(plaintext)), nil
}

var activeFileTransfersCount atomic.Int32

// SendFileInChunksAsync reads a file and pushes it to the client in chunks
func SendFileInChunksAsync(clientID, filePath, fileType string, metadata map[string]any, onComplete func()) {
	activeFileTransfersCount.Add(1)
	go func() {
		// Chunks are still queued when this returns, a barely fast-enough connection roughly takes recording's length in seconds to send it
		defer time.AfterFunc(globals.MaxRecordDuration, func() { activeFileTransfersCount.Add(-1) })
		const chunkSize = 1 * 1024 * 1024                 // 1 MiB chunks
		const delayBetweenChunks = 250 * time.Millisecond // 4/s rate limit = ~4 MiB/sec throughput

		fileEncryptionKey, err := config.Get().GetFileEncryptionKeyAES256()
		if err != nil {
			pushFileError(clientID, fmt.Sprintf("Failed to get decryption key: %v", err))
			return
		}

		reader, fileSize, err := decryptFileToReader(filePath, fileEncryptionKey)
		if err != nil {
			pushFileError(clientID, fmt.Sprintf("Failed to decrypt file: %v", err))
			return
		}

		totalChunks := int((fileSize + chunkSize - 1) / chunkSize)
		buffer := make([]byte, chunkSize)

		for chunkIndex := range totalChunks {
			n, err := io.ReadFull(reader, buffer)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				pushFileError(clientID, fmt.Sprintf("Failed to read chunk: %v", err))
				return
			}
			if n == 0 {
				break
			}

			payload := map[string]any{
				"success":     true,
				"fileType":    fileType,
				"chunkIndex":  chunkIndex,
				"totalChunks": totalChunks,
				"chunk":       buffer[:n],
			}
			if metadata != nil {
				payload["metadata"] = metadata
			}
			if err := Get().server.Push(clientID, MsgFileChunk, payload, Get().enqueueLowPrio); err != nil {
				log.Printf("RelayComm: File transfer failed: %v", err)
				return
			}

			if chunkIndex < totalChunks-1 {
				time.Sleep(delayBetweenChunks)
			}
		}

		if onComplete != nil {
			onComplete()
		}
	}()
}

func pushFileError(clientID, errorMsg string) {
	_ = Get().server.Push(clientID, MsgFileChunk, map[string]any{
		"success": false,
		"error":   errorMsg,
	}, Get().enqueueLowPrio)
}
