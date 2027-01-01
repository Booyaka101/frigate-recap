package mqtt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type publishedMsg struct {
	topic   string
	payload []byte
	retain  bool
}

type miniBroker struct {
	ln        net.Listener
	port      int
	connackRC byte
	mu        sync.Mutex
	clientIDs []string
	user      string
	pass      string
	msgs      []publishedMsg
}

func startMiniBroker(t *testing.T, connackRC byte) *miniBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &miniBroker{
		ln:        ln,
		port:      ln.Addr().(*net.TCPAddr).Port,
		connackRC: connackRC,
	}
	go b.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return b
}

func readPacket(conn net.Conn) (byte, []byte, error) {
	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil {
		return 0, nil, err
	}
	mult, rem := 1, 0
	for {
		var b [1]byte
		if _, err := io.ReadFull(conn, b[:]); err != nil {
			return 0, nil, err
		}
		rem += int(b[0]&0x7F) * mult
		if b[0]&0x80 == 0 {
			break
		}
		mult *= 128
	}
	body := make([]byte, rem)
	if _, err := io.ReadFull(conn, body); err != nil {
		return 0, nil, err
	}
	return first[0], body, nil
}

func (b *miniBroker) serve() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			hdr, body, err := readPacket(c)
			if err != nil || (hdr>>4) != 1 {
				return
			}
			idx := 2 + int(binary.BigEndian.Uint16(body[:2]))
			flags := body[idx+1]
			idx += 4
			cidLen := int(binary.BigEndian.Uint16(body[idx : idx+2]))
			clientID := string(body[idx+2 : idx+2+cidLen])
			idx += 2 + cidLen
			var user, pass string
			if flags&0x80 != 0 {
				l := int(binary.BigEndian.Uint16(body[idx : idx+2]))
				user = string(body[idx+2 : idx+2+l])
				idx += 2 + l
			}
			if flags&0x40 != 0 {
				l := int(binary.BigEndian.Uint16(body[idx : idx+2]))
				pass = string(body[idx+2 : idx+2+l])
			}
			b.mu.Lock()
			b.clientIDs = append(b.clientIDs, clientID)
			b.user, b.pass = user, pass
			b.mu.Unlock()
			_, _ = c.Write([]byte{0x20, 0x02, 0x00, b.connackRC})
			if b.connackRC != 0 {
				return
			}
			for {
				phdr, pbody, err := readPacket(c)
				if err != nil {
					return
				}
				switch phdr >> 4 {
				case 14:
					return
				case 3:
					retain := (phdr & 0x01) != 0
					qos := (phdr >> 1) & 0x03
					tl := int(binary.BigEndian.Uint16(pbody[:2]))
					topic := string(pbody[2 : 2+tl])
					pos := 2 + tl
					if qos == 1 {
						pid := pbody[pos : pos+2]
						pos += 2
						_, _ = c.Write([]byte{0x40, 0x02, pid[0], pid[1]})
					}
					b.mu.Lock()
					b.msgs = append(b.msgs, publishedMsg{topic: topic, payload: append([]byte(nil), pbody[pos:]...), retain: retain})
					b.mu.Unlock()
				}
			}
		}(conn)
	}
}

func TestMQTTPublishAuthDiscoveryAndValidation(t *testing.T) {
	b := startMiniBroker(t, 0)
	target, err := ResolveTarget("mqtt://ha_user:SUPER_SECRET_MQTT_PW@127.0.0.1:"+strconv.Itoa(b.port), "frigate_recap/status/", true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(target.Label(), "SUPER_SECRET_MQTT_PW") {
		t.Fatalf("password leaked in label: %s", target.Label())
	}
	manifest := map[string]any{
		"generated_at": "2026-12-27T00:15:00Z",
		"day":          "2026-12-26",
		"encoder":      "h264_nvenc",
		"included":     []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}},
	}
	res := PublishManifest(context.Background(), target, manifest, "front/yard+1#", 5*time.Second, func(string) {})
	if !res.OK || !res.Retained || !res.DiscoveryPublished {
		t.Fatalf("unexpected result: %+v", res)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.user != "ha_user" || b.pass != "SUPER_SECRET_MQTT_PW" || len(b.msgs) != 2 {
		t.Fatalf("broker mismatch: user=%q pass=%q msgs=%d", b.user, b.pass, len(b.msgs))
	}
	if b.msgs[0].topic != "homeassistant/sensor/frigate_recap/last_recap_front_yard_1/config" || !b.msgs[0].retain {
		t.Fatalf("bad discovery msg: %+v", b.msgs[0].topic)
	}
	var payload map[string]any
	if err := json.Unmarshal(b.msgs[1].payload, &payload); err != nil {
		t.Fatal(err)
	}
	if b.msgs[1].topic != "frigate_recap/status/front_yard_1" || payload["included_count"].(float64) != 2 {
		t.Fatalf("bad status msg: topic=%q payload=%v", b.msgs[1].topic, payload)
	}

	// Auth rejection (rc=4).
	badBroker := startMiniBroker(t, 4)
	t2, _ := ResolveTarget("127.0.0.1:"+strconv.Itoa(badBroker.port), "frigate_recap/status", false, false, nil)
	r2 := PublishManifest(context.Background(), t2, map[string]any{"day": "2026-12-26"}, "", 5*time.Second, func(string) {})
	if r2.OK || !strings.Contains(r2.Error, "bad username or password") {
		t.Fatalf("expected auth rejection, got %+v", r2)
	}

	// Config validation & no secret leak.
	for _, tc := range []struct {
		broker, topic string
		env           map[string]string
	}{
		{"broker.lan", "frigate/#", nil},
		{"broker.lan\n1883", "frigate_recap/status", nil},
		{"broker.lan", "frigate_recap/\nstatus", nil},
		{"broker.lan", "frigate_recap/status", map[string]string{"MQTT_PASSWORD": "secret"}},
	} {
		if _, err := ResolveTarget(tc.broker, tc.topic, false, false, tc.env); err == nil {
			t.Fatalf("expected error for %+v", tc)
		}
	}
	if _, err := ResolveTarget("mqtt://admin:LEAK_PW@broker.lan:99999", "frigate_recap/status", false, false, nil); err == nil || strings.Contains(err.Error(), "LEAK_PW") {
		t.Fatalf("bad port error leaked password or succeeded: %v", err)
	}
	if _, err := ResolveTarget("mqtts://broker.lan:8883", "frigate_recap/status", false, false, map[string]string{
		"FRIGATE_RECAP_MQTT_CA_CERT": filepath.Join(t.TempDir(), "missing.pem"),
	}); err == nil {
		t.Fatal("expected missing MQTT CA cert error")
	}
}

func TestMQTTClientIDUniquenessTLSAndCtxCancel(t *testing.T) {
	b := startMiniBroker(t, 0)
	target, err := ResolveTarget("127.0.0.1:"+strconv.Itoa(b.port), "frigate_recap/status", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if res := PublishManifest(context.Background(), target, map[string]any{"day": "2026-12-31"}, "", 5*time.Second, func(string) {}); !res.OK {
			t.Fatalf("publish %d failed: %+v", i, res)
		}
	}
	re := regexp.MustCompile(`^frigate-recap-\d+-[0-9a-f]{8}$`)
	b.mu.Lock()
	ids := append([]string(nil), b.clientIDs...)
	b.mu.Unlock()
	if len(ids) != 2 || !re.MatchString(ids[0]) || !re.MatchString(ids[1]) || ids[0] == ids[1] {
		t.Fatalf("expected two unique random client IDs, got %v", ids)
	}

	// Context cancellation closes stalled socket promptly.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stallLn.Close()
	go func() {
		conn, err := stallLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(5 * time.Second)
	}()
	stallTarget, _ := ResolveTarget("127.0.0.1:"+strconv.Itoa(stallLn.Addr().(*net.TCPAddr).Port), "frigate_recap/status", false, false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := PublishManifest(ctx, stallTarget, map[string]any{"day": "2026-12-31"}, "", 10*time.Second, func(string) {})
	if res.OK || time.Since(start) > 2*time.Second {
		t.Fatalf("expected prompt cancellation, elapsed=%v res=%+v", time.Since(start), res)
	}

	// mqtts:// with self-signed cert + custom CA succeeds.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(t.TempDir(), "mqtt-ca.pem")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	tlsLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tlsBroker := &miniBroker{ln: tlsLn, port: tlsLn.Addr().(*net.TCPAddr).Port}
	go tlsBroker.serve()
	t.Cleanup(func() { _ = tlsLn.Close() })

	tlsTarget, err := ResolveTarget("mqtts://127.0.0.1:"+strconv.Itoa(tlsBroker.port), "frigate_recap/status", false, false, map[string]string{
		"FRIGATE_RECAP_MQTT_CA_CERT": caPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := PublishManifest(context.Background(), tlsTarget, map[string]any{"day": "2026-12-31"}, "", 5*time.Second, func(string) {}); !res.OK {
		t.Fatalf("mqtts publish with custom CA failed: %+v", res)
	}
}
