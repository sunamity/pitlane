package api

import (
	"strings"
	"time"
)

// Devices: phones paired with the server. A person in the web UI starts a pairing
// (devices.pair_start), which gives a one-time code; the phone exchanges it (devices.pair) for a
// token of its own, owned by that person, and registers for push with it (devices.update).
// Revoking the device (devices.revoke, or tokens.revoke of its token) ends both.

// DeviceTokenPrefix names a device's token ("device:<id>"), the actor of what the device does.
// Token names made through tokens.create cannot contain ':' so they never collide.
const DeviceTokenPrefix = "device:"

// DevicePairTTL is how long a pairing code may be used, once.
const DevicePairTTL = 10 * time.Minute

// Push environments: APNs sandbox (a development build from Xcode) or production (TestFlight
// and the App Store).
const (
	PushSandbox    = "sandbox"
	PushProduction = "production"
)

// Device is a paired phone.
type Device struct {
	ID       string `json:"id"`
	Name     string `json:"name"`     // what the phone calls itself, e.g. "Jaroslav's iPhone"
	Platform string `json:"platform"` // e.g. "ios"
	// Person is who paired it: their login (a proxy-verified email, or a token name). It owns
	// the device.
	Person string `json:"person"`
	// TokenName is the device's token (DeviceTokenPrefix + ID): what it does is done as that.
	TokenName string    `json:"token_name"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
	// LastSeen is the device's last devices.update (an app reports in when it opens).
	LastSeen *time.Time   `json:"last_seen,omitempty"`
	Push     *DevicePush  `json:"push,omitempty"` // nil until the device registers for push
	Notify   DeviceNotify `json:"notify"`
}

// DevicePush is a device's push registration. The push token itself is never returned.
type DevicePush struct {
	Env          string    `json:"env"` // PushSandbox or PushProduction
	RegisteredAt time.Time `json:"registered_at"`
}

// DeviceNotify is what a device is told about by push.
type DeviceNotify struct {
	Failed      bool `json:"failed"`       // a run failed
	Approval    bool `json:"approval"`     // an approval waits for a person
	PRReady     bool `json:"pr_ready"`     // a pull request is ready to merge
	CloudWorker bool `json:"cloud_worker"` // a cloud worker started (it costs money)
	Passed      bool `json:"passed"`       // a run passed
	Offline     bool `json:"offline"`      // a machine went offline
}

// DefaultDeviceNotify is what a newly paired device is told about.
var DefaultDeviceNotify = DeviceNotify{Failed: true, Approval: true, PRReady: true, CloudWorker: true}

// DevicePairing is devices.pair_start's answer: what the phone needs, as a link (pitlane://pair,
// shown as a QR code) and as the server address and code to type in.
type DevicePairing struct {
	Code      string    `json:"code"`          // one-time, e.g. 7KQ2M-X9RTA; case and dashes do not matter
	Server    string    `json:"server"`        // the address the phone talks to
	Pin       string    `json:"pin,omitempty"` // the server key's pin, for a self-signed certificate
	Link      string    `json:"link"`          // pitlane://pair?server=…&code=…[&pin=…]
	Scopes    []string  `json:"scopes"`        // what the device's token will hold
	ExpiresAt time.Time `json:"expires_at"`
}

// DevicePairRequest is devices.pair.
type DevicePairRequest struct {
	Code     string `json:"code"`
	Name     string `json:"name"`     // up to 64 characters
	Platform string `json:"platform"` // e.g. "ios"
}

// DevicePaired is devices.pair's answer. The token is shown once.
type DevicePaired struct {
	Token  string `json:"token"`
	Device Device `json:"device"`
}

// DeviceUpdate is devices.update: what is set; nil fields stay. An empty push_token removes
// the push registration.
type DeviceUpdate struct {
	PushToken *string       `json:"push_token,omitempty"` // hex APNs device token
	PushEnv   *string       `json:"push_env,omitempty"`   // PushSandbox or PushProduction (default production)
	Notify    *DeviceNotify `json:"notify,omitempty"`
}

// IsDeviceToken reports whether a token name is a device's.
func IsDeviceToken(name string) bool { return strings.HasPrefix(name, DeviceTokenPrefix) }

// Device events.
const (
	EvDevicePaired  = "device.paired"
	EvDeviceRevoked = "device.revoked"
)
