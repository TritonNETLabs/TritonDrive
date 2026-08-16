package cloudsim

import (
	"math/rand/v2"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
)

// Conditions are how an account behaves: each request waits Latency, give
// or take up to Jitter, before it is answered.
type Conditions struct {
	Latency Duration `yaml:"latency" json:"latency"`
	Jitter  Duration `yaml:"jitter" json:"jitter"`
}

// delay is how long one request waits.
func (c Conditions) delay() time.Duration {
	d := time.Duration(c.Latency)
	if j := int64(c.Jitter); j > 0 {
		d += time.Duration(rand.Int64N(2*j+1) - j)
	}
	return max(d, 0)
}

// credential finds the access key in a signed request: in the
// Authorization header, or a presigned URL's X-Amz-Credential.
var credential = regexp.MustCompile(`Credential=([^/,\s]+)/`)

func accessKeyOf(authorization, rawQuery string) string {
	if m := credential.FindStringSubmatch(authorization); m != nil {
		return m[1]
	}
	if q, err := url.ParseQuery(rawQuery); err == nil {
		if c := q.Get("X-Amz-Credential"); c != "" {
			key, _, _ := strings.Cut(c, "/")
			return key
		}
	}
	return ""
}

// middleware applies each S3 account's conditions to its requests, and
// counts them, before the gateway answers.
func (s *Sim) middleware(c fiber.Ctx) error {
	a := s.byKey[accessKeyOf(c.Get("Authorization"), string(c.Request().URI().QueryString()))]
	if a == nil {
		return c.Next()
	}
	a.requests.Add(1)
	if d := a.conditions().delay(); d > 0 {
		time.Sleep(d)
	}
	return c.Next()
}
