package videogen

import (
	"context"
	"fmt"

	"github.com/fastclaw-ai/fastclaw/internal/toolproviders"
)

// None is a sentinel provider meaning "do not expose video_gen to the model."
// RegisterVideoGenChain detects "none" anywhere in the chain and skips
// registering video_gen altogether.
type None struct{}

func (None) Category() string     { return Category }
func (None) Name() string         { return "none" }
func (None) CredentialFree() bool { return true }

func (None) Execute(_ context.Context, _ toolproviders.Request) (toolproviders.Response, error) {
	return toolproviders.Response{}, fmt.Errorf("video_gen is disabled (provider = none)")
}
