package s3

import (
	"strings"
	"testing"
)

const (
	testAK    = "AKIDLEAKCHECK"
	testSK    = "SkLeakCheck123"
	testToken = "TokLeakCheck456"
	testHost  = "leakcheck-endpoint.internal"
	testCreds = "s3://" + testAK + ":" + testSK + "@bucket"
)

func TestParseURL(t *testing.T) {
	for name, tc := range map[string]struct {
		url  string
		want parsedURL
	}{
		"aws":           {"s3://bucket?region=eu-central-1", parsedURL{Bucket: "bucket", Region: "eu-central-1"}},
		"no query":      {"s3://bucket", parsedURL{Bucket: "bucket"}},
		"spaces around": {"  s3://bucket/  ", parsedURL{Bucket: "bucket"}},
		"prefix":        {"s3://bucket/a/b/?region=us-east-1", parsedURL{Bucket: "bucket", Prefix: "a/b", Region: "us-east-1"}},
		"uppercase":     {"S3://bucket", parsedURL{Bucket: "bucket"}},
		"creds": {
			testCreds + "?session_token=" + testToken,
			parsedURL{Bucket: "bucket", AccessKey: testAK, SecretKey: testSK, SessionToken: testToken},
		},
		"escaped creds": {
			"s3://ak:a%2Fb%2Bc%40d@bucket?session_token=a%2Bb%3D%3D",
			parsedURL{Bucket: "bucket", AccessKey: "ak", SecretKey: "a/b+c@d", SessionToken: "a+b=="},
		},
		"minio": {
			"s3://bucket?endpoint=http://127.0.0.1:9000&region=us-east-1&path_style=true",
			parsedURL{Bucket: "bucket", Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", PathStyle: true},
		},
		"r2": {
			"s3://bucket?endpoint=https://acct.r2.cloudflarestorage.com&region=auto",
			parsedURL{Bucket: "bucket", Endpoint: "https://acct.r2.cloudflarestorage.com", Region: "auto"},
		},
		"path_style off": {
			"s3://bucket?endpoint=http://minio:9000&path_style=false",
			parsedURL{Bucket: "bucket", Endpoint: "http://minio:9000"},
		},
		"acl on":  {"s3://bucket?acl=true", parsedURL{Bucket: "bucket", UseACL: true}},
		"acl off": {"s3://bucket?acl=false&path_style=0", parsedURL{Bucket: "bucket"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseURL(tc.url)
			if err != nil || got != tc.want {
				t.Fatalf("parseURL = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestEndpointDefaults(t *testing.T) {
	for host, want := range map[string]struct {
		region string
		path   bool
	}{
		"ACCT.R2.CloudflareStorage.com":    {"auto", false},
		"acct.eu.r2.cloudflarestorage.com": {"auto", false},
		"s3.us-west-004.backblazeb2.com":   {"us-west-004", false},
		"s3.us-west-1.idrivee2.com":        {"us-west-1", false},
		"s3.eu-central-1.wasabisys.com":    {"eu-central-1", false},
		"s3.us-gov-west-1.amazonaws.com":   {"us-gov-west-1", false},
		"nyc3.digitaloceanspaces.com":      {"", false},
		"t3.storage.dev":                   {"", false},
		"s3.internal.example.com":          {"", false},
		"s3.my-corp.example.com":           {"", false},
		"s3.corp-1.example.com":            {"", false},
		"notr2.cloudflarestorage.com":      {"", false},
		"minio":                            {"", true},
		"localhost:9000":                   {"", true},
		"127.0.0.1:9000":                   {"", true},
		"[::1]:9000":                       {"", true},
	} {
		p, err := parseURL("s3://bucket?endpoint=http://" + host)
		if err != nil || p.Region != want.region || p.PathStyle != want.path {
			t.Errorf("%s: region %q, path style %v, %v", host, p.Region, p.PathStyle, err)
		}
	}
}

// The endpoint copied with its bucket would store every file under a wrong key.
func TestEndpointWithBucket(t *testing.T) {
	for query, want := range map[string]string{
		"endpoint=https://acct.r2.cloudflarestorage.com/bucket":                  "must not have a path",
		"endpoint=http://minio:9000/bucket":                                      "must not have a path",
		"endpoint=https://acct.r2.cloudflarestorage.com/bucket&path_style=false": "must not have a path",
		"endpoint=https://Bucket.nyc3.digitaloceanspaces.com":                    "must not contain the bucket",
		"endpoint=https://acct.r2.cloudflarestorage.com/":                        "",
		"endpoint=https://example.com/s3&path_style=true":                        "",
		"endpoint=https://bucket.example.com&path_style=true":                    "",
		"endpoint=https://bucket.example.com&path_style=false":                   "",
		"endpoint=https://buckets.example.com":                                   "",
	} {
		_, err := parseURL("s3://bucket?" + query)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", query, err, want)
		}
	}
}

func FuzzParseURL(f *testing.F) {
	for _, seed := range []string{
		testCreds + "?endpoint=http://minio:9000&region=x", "s3://b/p?endpoint=https://s3.a-1.b.c&path_style=0",
		"s3://b?endpoint=http://[::1%25en0]:9000", "s3://b?endpoint=http://.", "s3:", "s3://b?endpoint=http://s3..-.x",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		p, err := parseURL(raw)
		if err != nil {
			if len(raw) > 12 && strings.Contains(err.Error(), raw) {
				t.Errorf("error quotes the URL: %v", err)
			}
			return
		}
		if p.Bucket == "" || (p.AccessKey == "") != (p.SecretKey == "") || (p.Endpoint == "" && p.PathStyle && !strings.Contains(raw, "path_style")) {
			t.Errorf("parseURL(%q) = %+v", raw, p)
		}
	})
}

// No error may quote any part of the URL that could be a secret.
func TestParseURLInvalid(t *testing.T) {
	for name, url := range map[string]string{
		"empty":                   "",
		"garbage":                 testSK,
		"http":                    "http://" + testAK + ":" + testSK + "@bucket",
		"gcs":                     "gcs://bucket",
		"opaque":                  "s3:" + testSK,
		"no bucket":               "s3://",
		"no bucket with path":     "s3:///" + testSK,
		"port":                    "s3://localhost:9000/bucket",
		"empty port":              "s3://bucket:/x",
		"secret starts with /":    "s3://" + testAK + ":/" + testSK + "@bucket",
		"secret starts with ?":    "s3://" + testAK + ":?" + testSK + "@bucket",
		"unescaped / in secret":   "s3://" + testAK + ":ab/" + testSK + "@bucket",
		"digits then /":           "s3://" + testAK + ":12/" + testSK + "@bucket",
		"space in bucket":         "s3://buc%20ket",
		"bad escape":              "s3://" + testAK + ":" + testSK + "%zz@bucket",
		"prefix dot dot":          testCreds + "/a/../b",
		"prefix escaped dot dot":  testCreds + "/a%2F..%2Fb",
		"prefix dot":              testCreds + "/./a",
		"prefix empty segment":    testCreds + "/a//b",
		"prefix backslash":        testCreds + `/a%5Cb`,
		"prefix control":          testCreds + "/a%01b",
		"prefix DEL":              testCreds + "/a%7Fb",
		"fragment":                testCreds + "/a#" + testSK,
		"user only":               "s3://" + testAK + "@bucket",
		"empty password":          "s3://" + testAK + ":@bucket",
		"empty user":              "s3://:" + testSK + "@bucket",
		"empty userinfo":          "s3://@bucket",
		"token without creds":     "s3://bucket?session_token=" + testToken,
		"empty token":             testCreds + "?session_token=",
		"token with raw plus":     testCreds + "?session_token=ab+" + testToken,
		"token split by &":        testCreds + "?session_token=ab&" + testToken,
		"secret as param name":    testCreds + "?" + testSK + "=1",
		"duplicate secret param":  testCreds + "?" + testSK + "=1&" + testSK + "=2",
		"duplicate param":         testCreds + "?region=a&region=b",
		"unknown param":           testCreds + "?regoin=a",
		"semicolon in query":      testCreds + "?region=a;session_token=" + testToken,
		"bad escape in query":     testCreds + "?acl=true%zz",
		"empty endpoint":          testCreds + "?endpoint=",
		"endpoint scheme":         testCreds + "?endpoint=ftp://" + testHost,
		"endpoint without scheme": testCreds + "?endpoint=" + testHost,
		"endpoint without host":   testCreds + "?endpoint=http://:9000",
		"endpoint userinfo":       testCreds + "?endpoint=https://u:" + testSK + "@" + testHost,
		"endpoint query":          testCreds + "?endpoint=https://" + testHost + "%3Fa%3Db",
		"endpoint fragment":       testCreds + "?endpoint=https://" + testHost + "%23f",
		"endpoint path":           testCreds + "?endpoint=http://" + testHost + "/" + testSK,
		"endpoint bad":            testCreds + "?endpoint=http://" + testHost + ":port",
		"path_style":              testCreds + "?path_style=" + testSK,
		"acl":                     testCreds + "?acl=" + testSK,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseURL(url)
			if err == nil {
				t.Fatalf("parseURL accepted it: %+v", got)
			}
			store, openErr := Driver.Open(url)
			if openErr == nil || store != nil {
				t.Fatalf("Open = %v, %v, want only an error", store, openErr)
			}
			for _, msg := range []string{err.Error(), openErr.Error()} {
				for _, secret := range []string{testAK, testSK, testToken, testHost, url} {
					if secret != "" && strings.Contains(msg, secret) {
						t.Errorf("error %q quotes %q", msg, secret)
					}
				}
			}
		})
	}
}

func TestDriverName(t *testing.T) {
	if Driver.Name != "s3" {
		t.Fatalf("Driver.Name = %q", Driver.Name)
	}
}
