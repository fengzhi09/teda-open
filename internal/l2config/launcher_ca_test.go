package l2config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

// fixtureCA 生成只用于本测试的 CA，并把它的 PEM 交给启动器进程的 NODE_EXTRA_CA_CERTS，
// 使 Node 内置根数组里多出这一张，从而能在无外网的条件下验证生成的是可解析、可用于 TLS 校验的信任库。
func fixtureCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "TEDA launcher fixture CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

const launcherChild = `const fs=require('fs');const tls=require('tls');const out={certs:0,hasExtra:false,ssl:process.env.SSL_CERT_FILE||null,extra:process.env.NODE_EXTRA_CA_CERTS||null,boot:process.env.TEDA_L2_BOOT||null,verified:'',bundleOnly:'',altname:'',otherCA:''};
const ca=fs.readFileSync(process.env.SSL_CERT_FILE);out.certs=(ca.toString().match(/-----BEGIN CERTIFICATE-----/g)||[]).length;out.hasExtra=ca.toString().includes('TEDA launcher fixture CA');
const trust=[ca,fs.readFileSync(process.env.FIXTURE_CA)];
function probe(port,opts){return new Promise((res)=>{const s=tls.connect(Object.assign({host:'127.0.0.1',port:port},opts),()=>{s.end();res('ok')});s.on('error',(e)=>res(e.code||'error'));});}
(async()=>{out.verified=await probe(GOOD,{ca:trust,rejectUnauthorized:true});out.bundleOnly=await probe(GOOD,{ca:ca,rejectUnauthorized:true});out.altname=await probe(GOOD,{ca:trust,rejectUnauthorized:true,servername:'wrong.invalid'});out.otherCA=await probe(BAD,{ca:trust,rejectUnauthorized:true});console.log(JSON.stringify(out));})();`
