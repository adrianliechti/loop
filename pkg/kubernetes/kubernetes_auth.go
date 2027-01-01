package kubernetes

import (
	"net/http"
	"net/url"
	"strings"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
)

// Credentials are what other tools need to talk to the API server.
type Credentials struct {
	Host string
	Port string

	URL *url.URL

	CAData   []byte
	KeyData  []byte
	CertData []byte

	Token string
}

func (c *client) Credentials() (*Credentials, error) {
	rc := rest.CopyConfig(c.Config())

	// Certificates may be given as files as well.
	if err := rest.LoadTLSFiles(rc); err != nil {
		return nil, err
	}

	u, _, err := rest.DefaultServerUrlFor(rc)

	if err != nil {
		return nil, err
	}

	port := u.Port()

	if port == "" {
		port = "443"

		if u.Scheme == "http" {
			port = "80"
		}
	}

	result := &Credentials{
		Host: u.Hostname(),
		Port: port,

		URL: u,

		CAData:   rc.CAData,
		KeyData:  rc.KeyData,
		CertData: rc.CertData,
	}

	tc, err := rc.TransportConfig()

	if err != nil {
		return nil, err
	}

	// Tokens may also come from a file or a plugin, so let the client build a
	// request and look at it.
	rt, err := transport.HTTPWrappersForConfig(tc, authWrapper{})

	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)

	if err != nil {
		return nil, err
	}

	resp, err := rt.RoundTrip(req)

	if err != nil {
		return nil, err
	}

	header := resp.Request.Header.Get("Authorization")

	if after, ok := strings.CutPrefix(header, "Bearer "); ok {
		result.Token = after
	}

	return result, nil
}

type authWrapper struct{}

func (authWrapper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       http.NoBody,

		Request: req,
	}, nil
}
