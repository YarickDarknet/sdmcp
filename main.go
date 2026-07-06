// sdmcp is an MCP adaptor for a stable-diffusion.cpp (sd.cpp) server. It exposes
// a single "generate_image" tool over StreamableHTTP so that llama.cpp's webui can
// let models generate images inline in their responses. The caller controls only the
// prompt and negative prompt; image size is fixed by the -size flag, and everything
// else (seed, sampler, steps, cfg, model) is configured on the sd.cpp server itself.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	listen = flag.String("listen", ":1235", "address this MCP server listens on")
	sdURL  = flag.String("sd-url", "http://localhost:1234", "base URL of the sd.cpp server")
	size   = flag.String("size", "512x512", "fixed image size sent to sd.cpp (WxH)")
	path   = flag.String("path", "/mcp", "MCP endpoint path")
)

// httpClient has no timeout: image generation can take many seconds and is bounded
// instead by the per-request context supplied by the MCP client.
var httpClient = &http.Client{}

// GenerateInput is the tool's argument schema. Only these two fields are exposed to
// the caller; the jsonschema tags become the parameter descriptions the model sees.
type GenerateInput struct {
	Prompt         string `json:"prompt" jsonschema:"a description of the image to generate"`
	NegativePrompt string `json:"negative_prompt,omitempty" jsonschema:"elements to avoid in the image (optional)"`
}

// sd.cpp uses the OpenAI-compatible /v1/images/generations endpoint.
type sdRequest struct {
	Prompt         string `json:"prompt"`
	Size           string `json:"size"`
	NegativePrompt string `json:"negative_prompt,omitempty"`
}

type sdResponse struct {
	Data []struct {
		B64JSON string `json:"b64_json"`
	} `json:"data"`
}

// generate calls sd.cpp and returns the decoded PNG bytes.
func generate(ctx context.Context, in GenerateInput) ([]byte, error) {
	reqBody, err := json.Marshal(sdRequest{
		Prompt:         in.Prompt,
		Size:           *size,
		NegativePrompt: in.NegativePrompt,
	})
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(*sdURL, "/") + "/v1/images/generations"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request to sd.cpp failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sd.cpp returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var sd sdResponse
	if err := json.Unmarshal(body, &sd); err != nil {
		return nil, fmt.Errorf("could not parse sd.cpp response: %w", err)
	}
	if len(sd.Data) == 0 || sd.Data[0].B64JSON == "" {
		return nil, fmt.Errorf("sd.cpp response contained no image")
	}

	png, err := base64.StdEncoding.DecodeString(sd.Data[0].B64JSON)
	if err != nil {
		return nil, fmt.Errorf("could not decode image data: %w", err)
	}
	return png, nil
}

// generateImage is the MCP tool handler. Returning an error packs it into an error
// tool result (IsError) for the client; on success it returns a single image content
// block, which the webui renders inline. Out is any, so no output schema is emitted
// and the Content we set is left as-is.
func generateImage(ctx context.Context, _ *mcp.CallToolRequest, in GenerateInput) (*mcp.CallToolResult, any, error) {
	png, err := generate(ctx, in)
	if err != nil {
		return nil, nil, fmt.Errorf("image generation failed: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			// Data is raw bytes; the SDK base64-encodes it on marshal.
			&mcp.ImageContent{Data: png, MIMEType: "image/png"},
			// The webui renders the image on the tool result itself. This text
			// steers the model away from re-surfacing it: without it, models tend
			// to echo the "[Attachment saved: ...]" placeholder they see in the
			// tool result into their reply as dead text.
			&mcp.TextContent{Text: "The generated image has already been displayed to the user. Briefly acknowledge it in your reply. Do not output the filename, an attachment tag, a markdown image, or a URL."},
		},
	}, nil, nil
}

// withCORS wraps the MCP handler with the CORS headers the webui's browser-based
// StreamableHTTP client needs, and answers preflight OPTIONS requests directly.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Accept, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
		h.Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
		h.Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	flag.Parse()

	server := mcp.NewServer(&mcp.Implementation{Name: "sdmcp", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "generate_image",
		Description: "Generate an image from a text prompt using Stable Diffusion. Returns the image inline. Use this when the user asks for a picture, drawing, illustration, or any visual.",
	}, generateImage)

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)

	mux := http.NewServeMux()
	mux.Handle(*path, handler)
	// Anything else (including "/") gets a hint pointing at the real endpoint,
	// so a misconfigured URL fails with a clear message instead of an opaque
	// browser "Failed to fetch".
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, "sdmcp: MCP endpoint is at %s — configure your client with this path.\n", *path)
	})

	// Wrap the whole mux so every response, including 404s and preflights on
	// wrong paths, carries CORS headers. No WriteTimeout: generation is slow
	// and the SSE stream must stay open.
	srv := &http.Server{Addr: *listen, Handler: withCORS(mux)}
	log.Printf("sdmcp listening on %s%s -> sd.cpp at %s (size %s)", *listen, *path, *sdURL, *size)
	log.Fatal(srv.ListenAndServe())
}
