package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kleinai/backend/pkg/proxyx"
)

func main() {
	statePath := "/app/storage/chatgpt_cf.json"
	raw, err := os.ReadFile(statePath)
	if err != nil {
		fmt.Println("read state:", err)
		return
	}
	var state struct {
		Cookies     string `json:"cookies"`
		CFClearance string `json:"cf_clearance"`
		ProxyURL    string `json:"proxy_url"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		fmt.Println("parse state:", err)
		return
	}
	fmt.Println("cf_clearance len:", len(state.CFClearance))
	fmt.Println("proxy_url:", state.ProxyURL)

	proxyURL, err := proxyx.Parse(state.ProxyURL)
	if err != nil {
		fmt.Println("parse proxy:", err)
		return
	}
	client, err := proxyx.BuildClient(proxyURL, 30*time.Second)
	if err != nil {
		fmt.Println("build client:", err)
		return
	}

	body := []byte(`{"gizmo_id":null,"requested_default_model":null,"conversation_id":null,"timezone_offset_min":-480,"system_hints":["picture_v2"]}`)
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/conversation/init", strings.NewReader(string(body)))
	if err != nil {
		fmt.Println("new req:", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://chatgpt.com")
	req.Header.Set("Referer", "https://chatgpt.com/")
	req.Header.Set("Cookie", state.Cookies)

	resp, err := client.Do(req)
	if err != nil {
		fmt.Println("request err:", err)
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	fmt.Println("HTTP status:", resp.StatusCode)
	fmt.Println("Body (first 200):", string(data[:min(200, len(data))]))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}