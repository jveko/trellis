package app

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	trellismcp "github.com/jveko/trellis/internal/mcp"
)

// mcpServerCache keeps one MCP server per effective configured provider-set
// fingerprint. Live key add/enable/disable/remove changes the sets, so the
// next MCP request rebuilds the server with fresh schemas and descriptions.
type mcpServerCache struct {
	mu          sync.Mutex
	base        trellismcp.Options
	setsFn      func() trellismcp.ProviderSets
	fingerprint string
	server      *sdk.Server
}

func newMCPServerCache(base trellismcp.Options, setsFn func() trellismcp.ProviderSets) *mcpServerCache {
	return &mcpServerCache{base: base, setsFn: setsFn}
}

// get returns the MCP server for the current effective provider sets. The
// server is rebuilt only when the provider-set fingerprint changes.
func (c *mcpServerCache) get() *sdk.Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.setsFn == nil {
		if c.server == nil {
			opts := c.base
			c.server = trellismcp.NewServer(opts)
			c.fingerprint = ""
		}
		return c.server
	}
	sets := c.setsFn()
	fp := providerSetsFingerprint(sets)
	if c.server != nil && c.fingerprint == fp {
		return c.server
	}
	opts := c.base
	opts.ProviderSets = &sets
	c.server = trellismcp.NewServer(opts)
	c.fingerprint = fp
	return c.server
}

// providerSetsFingerprint hashes the provider sets with length-prefixed
// fields, so distinct sets can never encode to the same byte sequence.
func providerSetsFingerprint(sets trellismcp.ProviderSets) string {
	h := sha256.New()
	var lenBuf [8]byte
	writeGroup := func(names []string) {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(names)))
		h.Write(lenBuf[:])
		for _, name := range names {
			binary.BigEndian.PutUint64(lenBuf[:], uint64(len(name)))
			h.Write(lenBuf[:])
			h.Write([]byte(name))
		}
	}
	writeGroup(sets.Search)
	writeGroup(sets.Extract)
	writeGroup(sets.Map)
	return hex.EncodeToString(h.Sum(nil))
}
