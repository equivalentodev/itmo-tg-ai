package mcpclient

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ReadDiscoveredResource lists resources before reading. The caller applies its specialist policy.
func (c *Client) ReadDiscoveredResource(ctx context.Context, uri string) (string, error) {
	session, _, err := c.ensure(ctx)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	for resource, err := range session.Resources(ctx, nil) {
		if err != nil {
			return "", err
		}
		if resource.URI != uri {
			continue
		}
		out, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			return "", err
		}
		if len(out.Contents) != 1 || out.Contents[0].URI != uri || len(out.Contents[0].Text) > 16000 {
			return "", fmt.Errorf("некорректный результат чтения ресурса")
		}
		return out.Contents[0].Text, nil
	}
	return "", fmt.Errorf("ресурс отсутствует")
}
