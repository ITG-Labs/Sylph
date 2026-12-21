package main

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func field(n protowire.Number, fields ...[]byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), bytes.Join(fields, nil))
}

func geoIP(code string) []byte {
	cidr := field(1, []byte{5, 0, 0, 0})
	cidr = protowire.AppendVarint(protowire.AppendTag(cidr, 2, protowire.VarintType), 8)
	return field(1, field(1, []byte(code)), field(2, cidr))
}

func main() {
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for _, name := range []string{"geoip-ru.srs", "geosite-ru.srs"} {
		if _, err := zw.Create(name); err != nil {
			log.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		log.Fatal(err)
	}
	const release = "/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/"
	files := map[string][]byte{
		release + "geoip.dat":    geoIP("RU"),
		release + "geosite.dat":  field(1, field(1, []byte("RU")), field(2, field(2, []byte("blocked.example")))),
		release + "sing-box.zip": archive.Bytes(),
		"/fixtures/geoip.dat":    geoIP("DE"),
	}
	mux := http.NewServeMux()
	for name, data := range files {
		mux.HandleFunc("GET "+name, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(data)
		})
		mux.HandleFunc("GET "+name+".sha256sum", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(data), path.Base(name))
		})
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	cert := &x509.Certificate{DNSNames: []string{"github.com"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := tls.Listen("tcp", ":443", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("/trust/fixture.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.Serve(listener, mux))
}
