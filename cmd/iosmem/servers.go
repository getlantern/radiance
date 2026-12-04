package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"log"
	"math/big"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getlantern/samizdat"
)

const (
	// serverName is the SNI the outbounds send; the servers present a
	// self-signed certificate for it, which samizdat clients accept without
	// a pin.
	serverName = "test.example.com"
	// sinkDomain is the domain the load connects to; the servers send its
	// connections to the sink instead of resolving it.
	sinkDomain = "burst.iosmem.test"
	// clientInfoMarker starts the client-info frame radiance sends ahead of
	// each stream; lantern-box's server strips it, so these servers must too.
	clientInfoMarker = "CLIENTINFO2 "
)

type serversOutput struct {
	Outbounds []map[string]any `json:"outbounds"`
	Sink      string           `json:"sink"`
}

// cmdServers runs the samizdat servers the simulated extension is pointed at,
// plus the sink the test domain leads to, until standard input closes. It
// first writes one JSON line to standard output: a serversOutput.
func cmdServers(args []string) error {
	fs := flag.NewFlagSet("servers", flag.ExitOnError)
	n := fs.Int("n", 6, "number of samizdat servers")
	listen := fs.String("listen", "127.0.0.1", "IP the servers listen on")
	verbose := fs.Bool("v", false, "log every proxied connection")
	fs.Parse(args)
	if os.Geteuid() == 0 {
		return errors.New("servers must not run as root")
	}

	sink, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go serveSink(sink)

	certPEM, keyPEM, err := selfSigned()
	if err != nil {
		return err
	}
	handler := func(ctx context.Context, conn net.Conn, dest string) {
		defer conn.Close()
		host, _, err := net.SplitHostPort(dest)
		if err != nil {
			return
		}
		target := dest
		if host == sinkDomain {
			target = sink.Addr().String()
		}
		up, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", target)
		if err != nil {
			log.Printf("dial %s for %s: %v", target, dest, err)
			return
		}
		defer up.Close()
		go func() {
			io.Copy(up, skipClientInfo(conn))
			if c, ok := up.(*net.TCPConn); ok {
				c.CloseWrite()
			}
		}()
		n, err := io.Copy(conn, up)
		if *verbose {
			log.Printf("%s: %d bytes down, err %v", dest, n, err)
		}
	}

	out := serversOutput{Sink: sink.Addr().String()}
	for i := range *n {
		priv, pub, err := samizdat.GenerateKeyPair()
		if err != nil {
			return err
		}
		short, err := samizdat.GenerateShortID()
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(*listen, "0"))
		if err != nil {
			return err
		}
		srv, err := samizdat.NewServer(samizdat.ServerConfig{
			PrivateKey: priv,
			ShortIDs:   [][8]byte{short},
			CertPEM:    certPEM,
			KeyPEM:     keyPEM,
			// lantern-box's samizdat inbound enables it by default.
			LeanH2:  true,
			Handler: handler,
		})
		if err != nil {
			return err
		}
		go srv.Serve(ln)
		port := ln.Addr().(*net.TCPAddr).Port
		out.Outbounds = append(out.Outbounds, map[string]any{
			"type":        "samizdat",
			"tag":         "samizdat-out-iosmem-" + strconv.Itoa(i+1),
			"server":      *listen,
			"server_port": port,
			"server_name": serverName,
			"public_key":  hex.EncodeToString(pub),
			"short_id":    hex.EncodeToString(short[:]),
		})
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		return err
	}
	io.Copy(io.Discard, os.Stdin)
	return nil
}

// serveSink answers each connection's first line, a decimal byte count, with
// that many bytes, then holds the connection until the client closes it.
func serveSink(ln net.Listener) {
	chunk := make([]byte, 32<<10)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			n, err := readCount(c)
			if err != nil {
				return
			}
			for n > 0 {
				w := min(n, len(chunk))
				if _, err := c.Write(chunk[:w]); err != nil {
					return
				}
				n -= w
			}
			io.Copy(io.Discard, c)
		}()
	}
}

// skipClientInfo returns the stream from conn after any leading client-info
// frame. It reads no further than a prefix that can't be the marker, so a
// short first write without one isn't held waiting for more.
func skipClientInfo(conn net.Conn) io.Reader {
	br := bufio.NewReader(conn)
	for n := 1; n <= len(clientInfoMarker); n++ {
		head, err := br.Peek(n)
		if err != nil || !strings.HasPrefix(clientInfoMarker, string(head)) {
			return br
		}
	}
	br.Discard(len(clientInfoMarker))
	dec := json.NewDecoder(br)
	var frame json.RawMessage
	if err := dec.Decode(&frame); err != nil {
		return errReader{err}
	}
	return io.MultiReader(dec.Buffered(), br)
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func readCount(r io.Reader) (int, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < 16 {
		if _, err := r.Read(b); err != nil {
			return 0, err
		}
		if b[0] == '\n' {
			return strconv.Atoi(string(line))
		}
		line = append(line, b[0])
	}
	return 0, errors.New("count line too long")
}

func selfSigned() (certPEM, keyPEM []byte, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serverName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{serverName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), nil
}
