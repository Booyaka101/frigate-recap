package mqtt

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/deliver"
)

const (
	DefaultMQTTPort  = 1883
	DefaultMQTTSPort = 8883
	DefaultTimeout   = 15 * time.Second
)

var connackReasons = map[byte]string{
	1: "unacceptable protocol version",
	2: "identifier rejected",
	3: "server unavailable",
	4: "bad username or password",
	5: "not authorized",
}

// Error represents a one-line MQTT failure.
type Error struct {
	Message string
	Config  bool
}

func (e *Error) Error() string { return e.Message }

// Target holds validated MQTT 3.1.1 broker settings and redacted secret values.
type Target struct {
	Host        string
	Port        int
	UseTLS      bool
	CACert      string
	InsecureTLS bool
	Topic       string
	Username    string
	HasUsername bool
	Password    string
	HasPassword bool
	Retain      bool
	HADiscovery bool
	Secrets     []string
}

func (t Target) TopicLabel(topic string) string {
	scheme := "mqtt"
	if t.UseTLS {
		scheme = "mqtts"
	}
	host := t.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d/%s", scheme, host, t.Port, topic)
}

func (t Target) Label() string {
	return t.TopicLabel(t.Topic)
}

// Result records the outcome of one MQTT publish call.
type Result struct {
	Target             string `json:"target"`
	OK                 bool   `json:"ok"`
	BytesSent          int    `json:"bytes_sent"`
	Retained           bool   `json:"retained"`
	DiscoveryPublished bool   `json:"discovery_published"`
	Error              string `json:"error"`
}

// MarshalJSON emits JSON null when Error is empty to match Python output.
func (r Result) MarshalJSON() ([]byte, error) {
	var errVal *string
	if r.Error != "" {
		e := r.Error
		errVal = &e
	}
	return json.Marshal(struct {
		Target             string  `json:"target"`
		OK                 bool    `json:"ok"`
		BytesSent          int     `json:"bytes_sent"`
		Retained           bool    `json:"retained"`
		DiscoveryPublished bool    `json:"discovery_published"`
		Error              *string `json:"error"`
	}{
		Target:             r.Target,
		OK:                 r.OK,
		BytesSent:          r.BytesSent,
		Retained:           r.Retained,
		DiscoveryPublished: r.DiscoveryPublished,
		Error:              errVal,
	})
}

// ResolveTarget parses and validates an MQTT broker URL or host[:port].
func ResolveTarget(broker, topic string, retain, haDiscovery bool, env map[string]string) (*Target, error) {
	raw := strings.TrimSpace(broker)
	if raw == "" {
		return nil, nil
	}
	if config.HasControlChars(raw) {
		return nil, &Error{Config: true, Message: "invalid --mqtt-broker: control characters are not allowed"}
	}
	cleanTopic := strings.TrimRight(strings.TrimSpace(topic), "/")
	if cleanTopic == "" || config.HasControlChars(cleanTopic) || strings.ContainsAny(cleanTopic, "#+") {
		return nil, &Error{Config: true, Message: "invalid --mqtt-topic: must be a concrete topic without wildcards or control chars"}
	}
	normalized := raw
	if !strings.Contains(normalized, "://") {
		normalized = "mqtt://" + normalized
	}
	u, err := url.Parse(normalized)
	if err != nil || (u.Scheme != "mqtt" && u.Scheme != "mqtts") || u.Hostname() == "" {
		return nil, &Error{Config: true, Message: "invalid --mqtt-broker (expected host[:port] or mqtt[s]://host[:port])"}
	}
	useTLS := u.Scheme == "mqtts"
	port := DefaultMQTTPort
	if useTLS {
		port = DefaultMQTTSPort
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, &Error{Config: true, Message: "invalid port in --mqtt-broker"}
		}
		port = n
	}
	if port < 1 || port > 65535 {
		return nil, &Error{Config: true, Message: fmt.Sprintf("invalid port %d in --mqtt-broker", port)}
	}

	var username, password string
	var hasUser, hasPass bool
	var rawPass string
	if u.User != nil {
		username = u.User.Username()
		hasUser = true
		if pw, ok := u.User.Password(); ok {
			password = pw
			rawPass = pw
			hasPass = true
		}
	} else {
		if eu := strings.TrimSpace(config.EnvLookup(env, "FRIGATE_RECAP_MQTT_USERNAME")); eu != "" {
			username, hasUser = eu, true
		} else if eu := strings.TrimSpace(config.EnvLookup(env, "MQTT_USERNAME")); eu != "" {
			username, hasUser = eu, true
		}
		if ep := config.EnvLookup(env, "FRIGATE_RECAP_MQTT_PASSWORD"); ep != "" {
			password, hasPass = ep, true
		} else if ep := config.EnvLookup(env, "MQTT_PASSWORD"); ep != "" {
			password, hasPass = ep, true
		}
	}
	if hasPass && (!hasUser || username == "") {
		// MQTT 3.1.1 [MQTT-3.1.2-22] forbids Password Flag=1 when User Name Flag=0.
		return nil, &Error{Config: true, Message: "MQTT password requires a username"}
	}
	seen := map[string]struct{}{}
	var secrets []string
	for _, s := range []string{password, rawPass, username} {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			secrets = append(secrets, s)
		}
	}
	caCert := strings.TrimSpace(config.EnvLookup(env, "FRIGATE_RECAP_MQTT_CA_CERT"))
	if caCert == "" {
		caCert = strings.TrimSpace(config.EnvLookup(env, "FRIGATE_CA_CERT"))
	}
	insecureTLS := config.ParseBoolEnv(config.EnvLookup(env, "FRIGATE_RECAP_MQTT_INSECURE_TLS"))
	if useTLS && (caCert != "" || insecureTLS) {
		if _, err := config.BuildTLSConfig(caCert, insecureTLS, u.Hostname()); err != nil {
			return nil, &Error{Config: true, Message: err.Error()}
		}
	}
	return &Target{
		Host:        u.Hostname(),
		Port:        port,
		UseTLS:      useTLS,
		CACert:      caCert,
		InsecureTLS: insecureTLS,
		Topic:       cleanTopic,
		Username:    username,
		HasUsername: hasUser,
		Password:    password,
		HasPassword: hasPass,
		Retain:      retain,
		HADiscovery: haDiscovery,
		Secrets:     secrets,
	}, nil
}

func encodeRemainingLength(length int) []byte {
	var out []byte
	for {
		b := byte(length % 128)
		length /= 128
		if length > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if length == 0 {
			break
		}
	}
	return out
}

func encodeStr(s string) []byte {
	out := make([]byte, 2+len(s))
	binary.BigEndian.PutUint16(out[:2], uint16(len(s)))
	copy(out[2:], s)
	return out
}

func makePacket(typeFlags byte, body []byte) []byte {
	rem := encodeRemainingLength(len(body))
	pkt := make([]byte, 0, 1+len(rem)+len(body))
	pkt = append(pkt, typeFlags)
	pkt = append(pkt, rem...)
	pkt = append(pkt, body...)
	return pkt
}

func connectPacket(clientID string, t *Target) []byte {
	flags := byte(0x02) // Clean Session
	payload := encodeStr(clientID)
	if t.HasUsername {
		flags |= 0x80
		payload = append(payload, encodeStr(t.Username)...)
	}
	if t.HasPassword {
		flags |= 0x40
		payload = append(payload, encodeStr(t.Password)...)
	}
	varHeader := encodeStr("MQTT")
	varHeader = append(varHeader, 4, flags, 0, 30)
	return makePacket(0x10, append(varHeader, payload...))
}

func publishPacket(topic string, payload []byte, retain bool, packetID uint16) []byte {
	header := byte(0x30 | (1 << 1)) // QoS 1
	if retain {
		header |= 0x01
	}
	body := encodeStr(topic)
	idBuf := make([]byte, 2)
	binary.BigEndian.PutUint16(idBuf, packetID)
	body = append(body, idBuf...)
	body = append(body, payload...)
	return makePacket(header, body)
}

// BuildMQTTPayload builds the secret-free summary published to the MQTT topic.
func BuildMQTTPayload(manifest map[string]any, camera string) map[string]any {
	payload := deliver.BuildWebhookSummary(manifest)
	if gen, ok := manifest["generated_at"].(string); ok && gen != "" {
		payload["generated_at"] = gen
	}
	if camera != "" {
		payload["camera"] = camera
	}
	return payload
}

// BuildHADiscoveryConfig returns the Home Assistant MQTT Discovery topic and sensor payload.
func BuildHADiscoveryConfig(topic, camera string) (string, map[string]any) {
	suffix := ""
	name := "Frigate Recap"
	if camera != "" {
		suffix = "_" + config.SafeSlug(camera)
		name = fmt.Sprintf("Frigate Recap (%s)", camera)
	}
	objectID := "last_recap" + suffix
	discTopic := fmt.Sprintf("homeassistant/sensor/frigate_recap/%s/config", objectID)
	cfg := map[string]any{
		"name":                  name,
		"unique_id":             "frigate_recap_" + objectID,
		"state_topic":           topic,
		"value_template":        "{{ value_json.included_count }}",
		"unit_of_measurement":   "clips",
		"icon":                  "mdi:filmstrip",
		"json_attributes_topic": topic,
		"device": map[string]any{
			"identifiers":  []string{"frigate_recap"},
			"name":         "Frigate Recap",
			"manufacturer": "Booyaka101",
			"model":        "frigate-recap",
		},
	}
	return discTopic, cfg
}

type mqttMsg struct {
	topic   string
	payload []byte
	retain  bool
}

func newClientID() string {
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Sprintf("frigate-recap-%d-%08x", os.Getpid(), uint32(time.Now().UnixNano()))
	}
	return fmt.Sprintf("frigate-recap-%d-%s", os.Getpid(), hex.EncodeToString(suffix[:]))
}

// PublishManifest sends the summary (and optional HA Discovery config) using QoS 1 MQTT 3.1.1.
func PublishManifest(ctx context.Context, target *Target, manifest map[string]any, camera string, timeout time.Duration, logFn func(string)) Result {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if logFn == nil {
		logFn = func(s string) { fmt.Println(s) }
	}
	topic := target.Topic
	if camera != "" {
		topic = target.Topic + "/" + config.SafeSlug(camera)
	}
	targetLabel := target.TopicLabel(topic)
	payloadBytes, _ := json.Marshal(BuildMQTTPayload(manifest, camera))

	var messages []mqttMsg
	if target.HADiscovery {
		discTopic, discCfg := BuildHADiscoveryConfig(topic, camera)
		discBytes, _ := json.Marshal(discCfg)
		messages = append(messages, mqttMsg{topic: discTopic, payload: discBytes, retain: true})
	}
	messages = append(messages, mqttMsg{topic: topic, payload: payloadBytes, retain: target.Retain})

	fail := func(err error) Result {
		msg := deliver.RedactSecrets(err.Error(), target.Secrets)
		res := Result{Target: targetLabel, OK: false, Retained: target.Retain, Error: msg}
		logFn(fmt.Sprintf("MQTT publish failed for %s: %s", res.Target, msg))
		return res
	}

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	var dialer net.Dialer
	rawConn, err := dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return fail(err)
	}
	defer rawConn.Close()
	stopCancel := context.AfterFunc(dialCtx, func() {
		_ = rawConn.Close()
	})
	defer stopCancel()

	var conn net.Conn = rawConn
	deadline := time.Now().Add(timeout)
	_ = conn.SetDeadline(deadline)

	if target.UseTLS {
		tlsCfg, err := config.BuildTLSConfig(target.CACert, target.InsecureTLS, target.Host)
		if err != nil {
			return fail(err)
		}
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			if dialCtx.Err() != nil {
				return fail(dialCtx.Err())
			}
			return fail(err)
		}
		conn = tlsConn
		_ = conn.SetDeadline(deadline)
	}

	clientID := newClientID()
	if _, err := conn.Write(connectPacket(clientID, target)); err != nil {
		if dialCtx.Err() != nil {
			return fail(dialCtx.Err())
		}
		return fail(err)
	}
	var connack [4]byte
	if _, err := io.ReadFull(conn, connack[:]); err != nil {
		if dialCtx.Err() != nil {
			return fail(dialCtx.Err())
		}
		return fail(&Error{Message: "broker closed connection unexpectedly"})
	}
	if connack[0] != 0x20 || connack[1] != 2 {
		return fail(&Error{Message: "unexpected CONNACK packet from MQTT broker"})
	}
	if rc := connack[3]; rc != 0 {
		reason, ok := connackReasons[rc]
		if !ok {
			reason = fmt.Sprintf("code %d", rc)
		}
		return fail(&Error{Message: "MQTT broker rejected connection: " + reason})
	}

	for i, msg := range messages {
		pid := uint16(i + 1)
		if _, err := conn.Write(publishPacket(msg.topic, msg.payload, msg.retain, pid)); err != nil {
			if dialCtx.Err() != nil {
				return fail(dialCtx.Err())
			}
			return fail(err)
		}
		var puback [4]byte
		if _, err := io.ReadFull(conn, puback[:]); err != nil {
			if dialCtx.Err() != nil {
				return fail(dialCtx.Err())
			}
			return fail(&Error{Message: "broker closed connection unexpectedly"})
		}
		if puback[0] != 0x40 || puback[1] != 2 || binary.BigEndian.Uint16(puback[2:4]) != pid {
			return fail(&Error{Message: "unexpected PUBACK packet from MQTT broker"})
		}
	}
	_, _ = conn.Write([]byte{0xE0, 0x00}) // DISCONNECT

	res := Result{
		Target:             targetLabel,
		OK:                 true,
		BytesSent:          len(payloadBytes),
		Retained:           target.Retain,
		DiscoveryPublished: target.HADiscovery,
	}
	logFn(fmt.Sprintf("published MQTT summary to %s (%d bytes)", res.Target, res.BytesSent))
	return res
}
