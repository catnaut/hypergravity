package plugins

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"

	"github.com/catnaut/hypergravity/core/kernel"
)

const (
	imageCountKey    = "imgcat.count"
	imageBytesKey    = "imgcat.bytes"
	maxImageBytesEnv = "HYPERGRAVITY_MAX_IMAGE_BYTES"
)

// Imgcat registers the `imgcat` BusyBox shim and `hypergravity/imgcat` RPC handler.
// Pass optional maxTotalBytes (0 = maxImages * maxImageBytes) to cap total raw image
// bytes per call for model/transport budgets.
func Imgcat(maxImages, maxImageBytes int, maxTotalBytes ...int) kernel.Plugin {
	if maxImages <= 0 {
		maxImages = 4
	}
	if maxImageBytes <= 0 {
		maxImageBytes = 4 << 20
	}
	totalCap := maxImages * maxImageBytes
	if len(maxTotalBytes) > 0 && maxTotalBytes[0] > 0 {
		totalCap = maxTotalBytes[0]
	}
	var mu sync.Mutex
	return kernel.PluginFunc{PluginName: "imgcat", Fn: func(h *kernel.Hooks) {
		h.Use(kernel.OrderOuter, func(c *kernel.CallContext, next kernel.Next) error {
			c.Req.Env[maxImageBytesEnv] = strconv.Itoa(maxImageBytes)
			return next(c)
		})
		h.AddShim("imgcat", func(ctx context.Context, args []string, env kernel.ShimEnv) int {
			if env.Sock == "" || env.CallID == "" {
				fmt.Fprintln(env.Stderr, "imgcat: missing HYPERGRAVITY_SOCK or HYPERGRAVITY_CALL_ID")
				return 1
			}
			limit := maxImageBytes
			if raw := os.Getenv(maxImageBytesEnv); raw != "" {
				if v, err := strconv.Atoi(raw); err == nil && v > 0 {
					limit = v
				}
			}
			payloads, err := readImgcatPayloadsFrom(args, limit, env.Stdin)
			if err != nil {
				fmt.Fprintln(env.Stderr, err)
				return 1
			}
			for i, pl := range payloads {
				res, err := env.CallRPC(ctx, "hypergravity/imgcat", pl)
				if err != nil {
					fmt.Fprintln(env.Stderr, "imgcat:", err)
					return 1
				}
				if m, ok := res.(map[string]any); ok {
					if skipped, _ := m["skipped"].(bool); skipped {
						name := "-"
						if i < len(args) {
							name = args[i]
						}
						fmt.Fprintf(env.Stderr, "imgcat: skipped %s (per-call image limit reached)\n", name)
					}
				}
			}
			return 0
		})
		h.AddDescription("Use imgcat <file> ... or pipe an image to imgcat (PNG, JPEG, GIF, WebP).")
		h.OnRPC("hypergravity/imgcat", func(c *kernel.RPCContext, payload map[string]any) (any, error) {
			if c.Call == nil {
				return nil, errors.New("imgcat: call is not active")
			}
			b64, _ := payload["data"].(string)
			if b64 == "" {
				return nil, errors.New("imgcat: missing image data")
			}
			if base64.StdEncoding.DecodedLen(len(b64)) > maxImageBytes+3 {
				return nil, fmt.Errorf("imgcat: image exceeds %d byte limit", maxImageBytes)
			}
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, errors.New("imgcat: invalid base64")
			}
			if len(raw) > maxImageBytes {
				return nil, fmt.Errorf("imgcat: image exceeds %d byte limit", maxImageBytes)
			}
			mime := imageType(raw)
			if mime == "" {
				return nil, errors.New("imgcat: expected PNG, JPEG, GIF or WebP")
			}
			mu.Lock()
			defer mu.Unlock()
			count := 0
			if v, ok := c.Call.Get(imageCountKey); ok {
				count, _ = v.(int)
			}
			usedBytes := 0
			if v, ok := c.Call.Get(imageBytesKey); ok {
				usedBytes, _ = v.(int)
			}
			if count >= maxImages || usedBytes+len(raw) > totalCap {
				return map[string]any{"skipped": true}, nil
			}
			c.Call.AppendBlock(kernel.ContentBlock{
				Type:     "image",
				MimeType: mime,
				Data:     base64.StdEncoding.EncodeToString(raw),
			})
			c.Call.Set(imageCountKey, count+1)
			c.Call.Set(imageBytesKey, usedBytes+len(raw))
			return map[string]any{"ok": true, "mimeType": mime}, nil
		})
	}}
}

func imageType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// ReadImgcatPayloads reads and validates image files (or stdin) for sending over $HYPERGRAVITY_SOCK.
func ReadImgcatPayloads(args []string, maxBytes int) ([]map[string]any, error) {
	return readImgcatPayloadsFrom(args, maxBytes, os.Stdin)
}

func readImgcatPayloadsFrom(args []string, maxBytes int, stdin io.Reader) ([]map[string]any, error) {
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	if len(args) == 0 {
		args = []string{"-"}
	}
	var out []map[string]any
	for _, name := range args {
		data, err := readImageArg(name, maxBytes, stdin)
		if err != nil {
			return nil, fmt.Errorf("imgcat: %s: %w", name, err)
		}
		out = append(out, map[string]any{
			"data": base64.StdEncoding.EncodeToString(data),
		})
	}
	return out, nil
}

func readImageArg(name string, maxBytes int, stdin io.Reader) ([]byte, error) {
	src := stdin
	if src == nil {
		src = os.Stdin
	}
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		src = f
	}
	data, err := io.ReadAll(io.LimitReader(src, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("image exceeds %d byte limit", maxBytes)
	}
	return data, nil
}
