package openviking

import (
	"context"
	"errors"
)

func (c *Client) WriteIfAbsent(ctx context.Context, rootURI, uri, content string, tags []string, vectorsOnly bool) (bool, FileContent, error) {
	return false, FileContent{}, errors.New("openviking: WriteIfAbsent stub")
}
