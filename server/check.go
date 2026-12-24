package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// check tests a running server the way two phones would use it:
// "phone B" listens for new files, "phone A" encrypts a change the same way the
// app does (AES-256-GCM, 12-byte nonce in front) and uploads it, then B is told
// about it, downloads it and decrypts it. Test files are named check-*.bin, which
// the app ignores, and are encrypted with a throwaway key.
func check(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: familysync check <server address, e.g. http://raspberrypi.local:8080> <family token>")
	}
	base := strings.TrimRight(args[0], "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	token := args[1]
	client := &http.Client{Timeout: 20 * time.Second}

	ok := func(format string, a ...any) { fmt.Printf("  ✓ "+format+"\n", a...) }
	fmt.Printf("Checking %s\n", base)

	// 1. Reachable?
	res, err := client.Get(base + "/healthz")
	if err != nil {
		return fmt.Errorf("can't reach the server: %w", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("server answered %s on /healthz", res.Status)
	}
	ok("server is reachable")

	// 2. Token accepted?
	var fam struct {
		Name    string `json:"name"`
		Files   int    `json:"files"`
		Bytes   int64  `json:"bytes"`
		Latest  int64  `json:"latest"`
		Version string `json:"version"`
	}
	if err := getJSON(client, base+"/v1/family", token, &fam); err != nil {
		return err
	}
	ok("token works for family %q (server %s, %d files stored, %s)", fam.Name, fam.Version, fam.Files, humanBytes(fam.Bytes))

	// 3. Phone B starts listening for new files.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	events := make(chan FileMeta, 8)
	listening := make(chan error, 1)
	go listen(ctx, base, token, fam.Latest, events, listening)
	if err := <-listening; err != nil {
		return fmt.Errorf("live updates: %w", err)
	}
	ok("live update stream is open")

	// 4. Phone A encrypts and uploads a change.
	key := make([]byte, 32)
	rand.Read(key)
	payload, _ := json.Marshal(map[string]any{
		"v": 1, "device": "check", "author": "familysync check",
		"ops": []map[string]any{{"c": "shopping", "i": "check-item", "f": "title", "v": `["Milk"]`, "t": time.Now().UTC().Format(time.RFC3339Nano)}},
	})
	sealed, err := seal(key, payload)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("check-%d.bin", time.Now().UnixMilli())
	req, _ := http.NewRequest("POST", base+"/v1/files?name="+name, bytes.NewReader(sealed))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	sentAt := time.Now()
	res, err = client.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	var up FileMeta
	if err := decodeResponse(res, &up); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	ok("uploaded an encrypted test change (%d bytes, file #%d)", up.Size, up.Seq)

	// 5. Phone B hears about it straight away.
	select {
	case m := <-events:
		if m.ID != up.ID {
			return fmt.Errorf("live update named a different file (%s) than the one uploaded", m.Name)
		}
		ok("live update arrived after %s", time.Since(sentAt).Round(time.Millisecond))
	case <-time.After(10 * time.Second):
		return errors.New("no live update within 10 seconds (a proxy in front of the server may be buffering; see the README)")
	}

	// 6. Listing shows it.
	var list struct {
		Files []FileMeta `json:"files"`
	}
	if err := getJSON(client, fmt.Sprintf("%s/v1/files?after=%d", base, fam.Latest), token, &list); err != nil {
		return err
	}
	found := false
	for _, f := range list.Files {
		found = found || f.ID == up.ID
	}
	if !found {
		return errors.New("uploaded file is missing from the file list")
	}
	ok("file list shows it")

	// 7. Download and decrypt.
	req, _ = http.NewRequest("GET", base+"/v1/files/"+up.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err = client.Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("download: server answered %s", res.Status)
	}
	plain, err := openSealed(key, body)
	if err != nil || !bytes.Equal(plain, payload) {
		return errors.New("downloaded file does not decrypt to what was uploaded")
	}
	ok("downloaded and decrypted it: contents match")

	// 8. Wrong token is refused.
	req, _ = http.NewRequest("GET", base+"/v1/family", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	if res, err = client.Do(req); err == nil {
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			return fmt.Errorf("a wrong token was not refused (got %s)", res.Status)
		}
		ok("a wrong token is refused")
	}

	if strings.HasPrefix(base, "http://") {
		fmt.Println("\nNote: this is plain HTTP. That's fine on the home network because the files are")
		fmt.Println("encrypted anyway, but the token travels in the clear; use HTTPS from outside the home.")
	}
	fmt.Println("\nAll good. The server is ready for the app.")
	return nil
}

// listen reads the events stream and forwards file events. It reports on ready once connected.
func listen(ctx context.Context, base, token string, after int64, out chan<- FileMeta, ready chan<- error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/events?after=%d", base, after), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		ready <- err
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		ready <- fmt.Errorf("server answered %s", res.Status)
		return
	}
	ready <- nil
	sc := bufio.NewScanner(res.Body)
	event := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: ") && event == "file":
			var m FileMeta
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m) == nil {
				out <- m
			}
		case line == "":
			event = ""
		}
	}
}

func getJSON(c *http.Client, url, token string, v any) error {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	return decodeResponse(res, v)
}

func decodeResponse(res *http.Response, v any) error {
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return errors.New("the server refused the family token")
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&e)
		return fmt.Errorf("server answered %s: %s", res.Status, e.Error)
	}
	return json.NewDecoder(res.Body).Decode(v)
}

// seal and open match the app's Crypto.kt: nonce(12) || ciphertext || tag(16).
func seal(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, 12)
	rand.Read(nonce)
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func openSealed(key, data []byte) ([]byte, error) {
	if len(data) < 12+16 {
		return nil, errors.New("too short")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, _ := cipher.NewGCM(block)
	return gcm.Open(nil, data[:12], data[12:], nil)
}
