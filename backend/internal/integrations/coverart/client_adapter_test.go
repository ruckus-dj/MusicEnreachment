package coverart

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

func newClientWithEndpoint(client *http.Client, endpoint string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid cover art test endpoint")
	}
	return newClient(client, strings.TrimRight(endpoint, "/"), u.Host), nil
}
