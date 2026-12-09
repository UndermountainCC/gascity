package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestPreflightProbesLogInAsTheScopeNativeOpenUser pins the Dolt user the
// native-store preflight's two direct SQL probes log in as: the database
// project_id read (preflightDatabaseProjectIDReader) and the schema cursor read
// (preflightDatabaseSchemaCursorsReader, through withScopeDoltConn).
//
// A k8s agent pod's .beads/config.yaml names the hosted endpoint but no
// dolt.user; the pod's identity is GC_DOLT_USER (with GC_DOLT_PASSWORD). The
// probes took the user from config.yaml alone, so every in-pod gc that opened
// the store natively (gc prime --hook, for one) first logged in as root with
// the pod user's password: two "Error authenticating user root" on the hosted
// Dolt per process. The native open itself resolves the user through doltauth
// (GC_DOLT_USER over the scope's dolt.user), so the probes must too.
func TestPreflightProbesLogInAsTheScopeNativeOpenUser(t *testing.T) {
	cases := []struct {
		name       string
		configUser string
		envUser    string
		want       string
	}{
		{name: "env user and no config user", envUser: "pilot", want: "pilot"},
		{name: "env user over config user", configUser: "agent", envUser: "pilot", want: "pilot"},
		{name: "config user without env user", configUser: "agent", want: "agent"},
		{name: "root stays the default", want: "root"},
	}
	probes := []struct {
		name string
		run  func(cityPath string) error
	}{
		{name: "project id", run: func(cityPath string) error {
			_, _, err := preflightDatabaseProjectIDReader(cityPath)(cityPath)
			return err
		}},
		{name: "schema cursors", run: func(cityPath string) error {
			_, _, err := preflightDatabaseSchemaCursorsReader(cityPath)(cityPath)
			return err
		}},
	}
	for _, probe := range probes {
		for _, tc := range cases {
			t.Run(probe.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("GC_DOLT_USER", tc.envUser)
				t.Setenv("GC_DOLT_PASSWORD", "pod-user-secret")

				server := startLoginRecordingMySQL(t)
				cityPath := writeHostedCanonicalScope(t, server.port, tc.configUser)

				if err := probe.run(cityPath); err == nil {
					t.Fatal("probe succeeded against a server that refuses every login; want the 1045 refusal")
				}
				users := server.users()
				if len(users) == 0 {
					t.Fatal("probe never logged in")
				}
				for _, got := range users {
					if got != tc.want {
						t.Fatalf("probe logged in as %q (all logins %q), want %q: the native open logs in as %q, so the probe sends %q the pod user's GC_DOLT_PASSWORD",
							got, users, tc.want, tc.want, got)
					}
				}
			})
		}
	}
}

// writeHostedCanonicalScope writes a city scope shaped like a k8s pod's: a
// city_canonical hosted endpoint on 127.0.0.1:port whose config.yaml names
// dolt.user only when user is non-empty.
func writeHostedCanonicalScope(t *testing.T, port int, user string) string {
	t.Helper()
	cityPath := t.TempDir()
	beadsDir := filepath.Join(cityPath, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := "issue_prefix: k8\n" +
		"gc.endpoint_origin: city_canonical\n" +
		"gc.endpoint_status: verified\n" +
		"dolt.auto-start: false\n" +
		"dolt.host: 127.0.0.1\n" +
		"dolt.port: " + strconv.Itoa(port) + "\n"
	if user != "" {
		config += "dolt.user: " + user + "\n"
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	metadata := `{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_database":"bd_k8spilot"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	return cityPath
}

// loginRecordingMySQL is a MySQL-protocol listener that records the user name
// of every login it is sent and refuses each one with Error 1045, as a Dolt
// server refuses a user it does not know.
type loginRecordingMySQL struct {
	port int

	mu     sync.Mutex
	logins []string
}

func (s *loginRecordingMySQL) users() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.logins...)
}

func startLoginRecordingMySQL(t *testing.T) *loginRecordingMySQL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &loginRecordingMySQL{port: ln.Addr().(*net.TCPAddr).Port}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close() //nolint:errcheck // test listener
				if user, ok := refuseMySQLLogin(conn); ok {
					s.mu.Lock()
					s.logins = append(s.logins, user)
					s.mu.Unlock()
				}
			}()
		}
	}()
	return s
}

// refuseMySQLLogin sends a protocol-41 handshake, reads the client's handshake
// response, answers it with Error 1045 and returns the user it named.
func refuseMySQLLogin(conn net.Conn) (string, bool) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	const (
		clientLongPassword     = 0x00000001
		clientConnectWithDB    = 0x00000008
		clientProtocol41       = 0x00000200
		clientSecureConnection = 0x00008000
		clientPluginAuth       = 0x00080000
	)
	caps := uint32(clientLongPassword | clientConnectWithDB | clientProtocol41 | clientSecureConnection | clientPluginAuth)
	scramble := []byte("abcdefghijklmnopqrst") // 20 bytes

	var hs bytes.Buffer
	hs.WriteByte(10) // protocol version
	hs.WriteString("8.0.33-login-recorder\x00")
	_ = binary.Write(&hs, binary.LittleEndian, uint32(1)) // connection id
	hs.Write(scramble[:8])
	hs.WriteByte(0)
	_ = binary.Write(&hs, binary.LittleEndian, uint16(caps&0xffff))
	hs.WriteByte(0x21)                                         // utf8_general_ci
	_ = binary.Write(&hs, binary.LittleEndian, uint16(0x0002)) // SERVER_STATUS_AUTOCOMMIT
	_ = binary.Write(&hs, binary.LittleEndian, uint16(caps>>16))
	hs.WriteByte(byte(len(scramble) + 1))
	hs.Write(make([]byte, 10))
	hs.Write(scramble[8:])
	hs.WriteByte(0)
	hs.WriteString("mysql_native_password\x00")
	if err := writeMySQLPacket(conn, 0, hs.Bytes()); err != nil {
		return "", false
	}

	r := bufio.NewReader(conn)
	header := make([]byte, 4)
	if _, err := io.ReadFull(r, header); err != nil {
		return "", false
	}
	length := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return "", false
	}
	// capability flags (4), max packet size (4), charset (1), filler (23),
	// then the NUL-terminated user name.
	const userOffset = 32
	if len(payload) <= userOffset {
		return "", false
	}
	end := bytes.IndexByte(payload[userOffset:], 0)
	if end < 0 {
		return "", false
	}
	user := string(payload[userOffset : userOffset+end])

	var refusal bytes.Buffer
	refusal.WriteByte(0xff)
	_ = binary.Write(&refusal, binary.LittleEndian, uint16(1045))
	refusal.WriteString("#28000")
	refusal.WriteString("Access denied for user '" + user + "'")
	_ = writeMySQLPacket(conn, header[3]+1, refusal.Bytes())
	return user, true
}

func writeMySQLPacket(w io.Writer, seq byte, payload []byte) error {
	header := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	_, err := w.Write(append(header, payload...))
	return err
}
