package s3

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type parsedURL struct {
	Bucket string
	Prefix string
	// Region is the one of the URL, or the one its endpoint implies.
	Region   string
	Endpoint string
	// PathStyle is the one of the URL, or the default for its endpoint.
	PathStyle    bool
	UseACL       bool
	AccessKey    string
	SecretKey    string
	SessionToken string
}

var queryParams = []string{"region", "endpoint", "path_style", "acl", "session_token"}

// parseURL parses an s3:// driver URL without ever quoting rawURL, credentials,
// or query values in returned errors.
func parseURL(rawURL string) (parsedURL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "s3") {
		return parsedURL{}, errors.New("s3: invalid URL: use s3://[key:secret@]bucket[/prefix]?region=REGION")
	}
	if u.Host == "" {
		return parsedURL{}, errors.New("s3: URL requires a bucket name")
	}
	// Any colon, not only a port: an unescaped "/" or "?" starting a secret
	// leaves "key:" as the host, which would make the access key the bucket and
	// the secret an object key prefix.
	if strings.Contains(u.Host, ":") {
		return parsedURL{}, errors.New("s3: URL bucket must not include a port; pass custom endpoints via ?endpoint=http://host:port")
	}
	bucket := u.Hostname()
	if bucket == "" || strings.ContainsAny(bucket, " \t\r\n/") {
		return parsedURL{}, errors.New("s3: invalid bucket name")
	}

	if u.Fragment != "" {
		return parsedURL{}, errors.New(`s3: URL must not have a fragment; percent-encode "#" as %23`)
	}

	prefix, err := cleanPrefix(u.Path)
	if err != nil {
		return parsedURL{}, err
	}

	out := parsedURL{
		Bucket: bucket,
		Prefix: prefix,
	}

	if u.User != nil {
		ak := u.User.Username()
		sk, hasSecret := u.User.Password()
		if ak == "" || !hasSecret || sk == "" {
			return parsedURL{}, errors.New("s3: URL userinfo must include both access key and secret key")
		}
		out.AccessKey = ak
		out.SecretKey = sk
	}

	// u.Query drops what it cannot parse, so "acl=true;..." would be ignored.
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return parsedURL{}, errors.New("s3: invalid query string")
	}
	var endpointHost, endpointPath string
	for k, vals := range q {
		// An unknown name may be a piece of a badly escaped secret: not quoted.
		if !slices.Contains(queryParams, k) {
			return parsedURL{}, fmt.Errorf("s3: unknown query parameter (supported: %s)", strings.Join(queryParams, ", "))
		}
		if len(vals) > 1 {
			return parsedURL{}, fmt.Errorf("s3: duplicate query parameter %q", k)
		}
		v := strings.TrimSpace(vals[0])
		switch k {
		case "region":
			out.Region = v
		case "endpoint":
			if v == "" {
				return parsedURL{}, errors.New("s3: endpoint must not be empty")
			}
			ep, err := url.Parse(v)
			if err != nil || (ep.Scheme != "http" && ep.Scheme != "https") || ep.Hostname() == "" || ep.User != nil || ep.RawQuery != "" || ep.Fragment != "" {
				return parsedURL{}, errors.New("s3: invalid endpoint URL: use http://host[:port] or https://host[:port]")
			}
			out.Endpoint = v
			endpointHost, endpointPath = strings.ToLower(ep.Hostname()), ep.Path
		case "path_style":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return parsedURL{}, errors.New("s3: path_style must be true or false")
			}
			out.PathStyle = b
		case "acl":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return parsedURL{}, errors.New("s3: acl must be true or false")
			}
			out.UseACL = b
		case "session_token":
			if v == "" {
				return parsedURL{}, errors.New("s3: session_token must not be empty")
			}
			// A raw "+" of a base64 token decodes to a space.
			if strings.Contains(vals[0], " ") {
				return parsedURL{}, errors.New(`s3: session_token must not contain spaces; percent-encode "+" as %2B`)
			}
			out.SessionToken = v
		}
	}

	if out.Region == "" {
		out.Region = hostRegion(endpointHost)
	}
	if endpointHost != "" && !q.Has("path_style") {
		out.PathStyle = pathStyleHost(endpointHost)
		if !out.PathStyle && strings.HasPrefix(endpointHost, strings.ToLower(bucket)+".") {
			return parsedURL{}, errors.New("s3: the endpoint must not contain the bucket: remove it from the host, or set path_style if the service really has this name")
		}
	}
	// Consoles show the endpoint followed by the bucket, which would end in every key.
	if strings.Trim(endpointPath, "/") != "" && (!out.PathStyle || !q.Has("path_style")) {
		return parsedURL{}, errors.New("s3: the endpoint must not have a path: remove the bucket from it, or set path_style=true if the service is under a path")
	}
	if out.SessionToken != "" && out.AccessKey == "" {
		return parsedURL{}, errors.New("s3: session_token requires static credentials in the URL")
	}
	return out, nil
}

var regionLabel = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

// hostRegion returns the region an endpoint's host implies, or "". The label after
// "s3" is a region only when it looks like one of AWS, as in
// s3.us-west-1.idrivee2.com: s3.my-corp.example.com names none.
func hostRegion(host string) string {
	if strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
		return "auto"
	}
	labels := strings.Split(host, ".")
	if len(labels) >= 3 && labels[0] == "s3" && regionLabel.MatchString(labels[1]) {
		return labels[1]
	}
	return ""
}

// pathStyleHost reports whether bucket.host cannot resolve: host is a single
// name, such as localhost or a container's, or an IP address.
func pathStyleHost(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil || !strings.Contains(host, ".")
}

// cleanPrefix validates and normalizes an optional bucket key prefix.
func cleanPrefix(raw string) (string, error) {
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		return "", nil
	}
	for i := range len(trimmed) {
		c := trimmed[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "", errors.New("s3: prefix contains forbidden characters")
		}
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("s3: prefix contains invalid segment")
		}
	}
	return trimmed, nil
}
