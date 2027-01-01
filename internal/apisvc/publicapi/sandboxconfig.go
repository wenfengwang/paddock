// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"bytes"
	"cmp"
	"errors"
	"net"
	"regexp"
	"strings"

	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const (
	maxSandboxKey = 1024
	maxBaseImage  = 256
	maxSSHUser    = 64
	maxSSHKey     = 16384
)

var baseImageRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)

// configOf is the configuration of a kind in a request, a stored provider or an answer. A field has the same name in
// each of them, and an answer has none for the secrets.
func configOf(m proto.Message, kind string) protoreflect.Message {
	r := m.ProtoReflect()
	return r.Mutable(r.Descriptor().Fields().ByName(protoreflect.Name(kind))).Message()
}

// fill sets each field of to that from has set under the same name.
func fill(to, from protoreflect.Message) {
	from.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if own := to.Descriptor().Fields().ByName(fd.Name()); own != nil {
			to.Set(own, v)
		}
		return true
	})
}

// checkConfig gives a configuration its defaults, and refuses one that cannot work.
func checkConfig(config proto.Message) (err error) {
	switch c := config.(type) {
	case *publicv1.E2BProviderConfigInput:
		if c.Domain = cmp.Or(c.Domain, new("e2b.app")); len(*c.Domain) > maxHostBytes || !anyHostRE.MatchString(*c.Domain) {
			return badConfig("domain", "be a lowercase host name such as e2b.app")
		}
		err = checkVendor(c)
	case *publicv1.InstaboxProviderConfigInput:
		endpoint, bad := checkHTTPSURL("config.endpoint", *cmp.Or(c.Endpoint, new("https://api.instabox.sh")))
		c.Endpoint, err = &endpoint, cmp.Or(bad, checkVendor(c))
	case *publicv1.SSHProviderConfigInput:
		c.Port = cmp.Or(c.Port, new(int64(22)))
		err = checkSSH(c)
	}
	return cmp.Or(err, checkIdleSleep("config.idleSleepSeconds", config.(interface{ GetIdleSleepSeconds() int64 }).GetIdleSleepSeconds()))
}

func badConfig(field, want string, args ...any) error {
	field = "config." + field
	return apierror.Invalid(field, field+" must "+want, args...)
}

func checkVendor(c interface {
	GetApiKey() string
	GetImage() string
}) error {
	if err := checkPrintableKey("config.apiKey", c.GetApiKey(), 1, maxSandboxKey); err != nil {
		return err
	}
	if len(c.GetImage()) > maxBaseImage || !baseImageRE.MatchString(c.GetImage()) {
		return badConfig("image", "match %s, at most %d bytes", baseImageRE, maxBaseImage)
	}
	return nil
}

func checkSSH(c *publicv1.SSHProviderConfigInput) error {
	odd := func(r rune) bool { return r <= ' ' || r == 0x7f }
	_, err := gossh.ParsePrivateKey([]byte(c.PrivateKey))
	var locked *gossh.PassphraseMissingError
	_, _, _, rest, bad := gossh.ParseAuthorizedKey([]byte(c.HostKey))
	switch {
	case c.Host == "" || len(c.Host) > maxHostBytes || strings.ContainsFunc(c.Host, odd) || strings.ContainsAny(c.Host, "[]") ||
		strings.Contains(c.Host, ":") && net.ParseIP(c.Host) == nil:
		return badConfig("host", "be a host name or an IP address, at most %d bytes", maxHostBytes)
	case *c.Port < 1 || *c.Port > 65535:
		return badConfig("port", "be a whole number from 1 to 65535")
	case c.User == "" || len(c.User) > maxSSHUser || strings.ContainsFunc(c.User, odd) || strings.ContainsAny(c.User, "@:"):
		return badConfig("user", "be a login account name, at most %d bytes", maxSSHUser)
	case c.User == "user":
		return badConfig("user", "be an account other than user, the account the sandbox runs as")
	case errors.As(err, &locked):
		return badConfig("privateKey", "have no passphrase")
	case err != nil || len(c.PrivateKey) > maxSSHKey:
		return badConfig("privateKey", "be a private key in OpenSSH format, at most %d bytes", maxSSHKey)
	case bad != nil || len(bytes.TrimSpace(rest)) > 0 || len(c.HostKey) > maxSSHKey:
		return badConfig("hostKey", "be one public key in authorized_keys form, at most %d bytes", maxSSHKey)
	}
	return nil
}
