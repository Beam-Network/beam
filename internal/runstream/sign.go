package runstream

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

func ChainGenesis(runID, lane, fromSeat, toSeat string, streamID [16]byte) [32]byte {
	hash := sha256.New()
	hash.Write([]byte(ChainDomain + "\n" + runID + "\n" + lane + "\n" + fromSeat + "\n" + toSeat + "\n"))
	hash.Write(streamID[:])
	var head [32]byte
	hash.Sum(head[:0])
	return head
}

func ChainStep(previous [32]byte, header []byte, payloadSHA256 [32]byte) [32]byte {
	hash := sha256.New()
	hash.Write(previous[:])
	if len(header) >= flagsOffset+2 {
		hash.Write(header[:flagsOffset])
		var flags [2]byte
		binary.BigEndian.PutUint16(flags[:], binary.BigEndian.Uint16(header[flagsOffset:])&^FlagRetransmit)
		hash.Write(flags[:])
		hash.Write(header[flagsOffset+2:])
	} else {
		hash.Write(header)
	}
	hash.Write(payloadSHA256[:])
	var head [32]byte
	hash.Sum(head[:0])
	return head
}

func GrantSigningText(grant PairGrant) []byte {
	body := jcsObject(map[string]string{
		"run_id":    jcsString(grant.RunID),
		"epoch":     strconv.FormatUint(grant.Epoch, 10),
		"lane":      jcsString(grant.Lane),
		"from_seat": jcsString(grant.FromSeat),
		"to_seat":   jcsString(grant.ToSeat),
		"carrier":   jcsString(grant.Carrier),
		"not_after": jcsString(grant.NotAfter),
	})
	return signingText(GrantDomain, body)
}

func SignGrant(grant PairGrant, engineKeyID string, key ed25519.PrivateKey) PairGrant {
	grant.Type = TypePairGrant
	grant.EngineKeyID = engineKeyID
	grant.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, GrantSigningText(grant)))
	return grant
}

func VerifyGrant(grant PairGrant, engineKey ed25519.PublicKey) bool {
	return verifyText(GrantSigningText(grant), grant.Signature, engineKey)
}

func ReceiptSigningText(runID string, receipt Receipt) []byte {
	body := jcsObject(map[string]string{
		"run_id":     jcsString(runID),
		"lane":       jcsString(receipt.Lane),
		"from_seat":  jcsString(receipt.FromSeat),
		"to_seat":    jcsString(receipt.ToSeat),
		"stream_id":  jcsString(receipt.StreamID),
		"seq":        "[" + strconv.FormatUint(receipt.Seq[0], 10) + "," + strconv.FormatUint(receipt.Seq[1], 10) + "]",
		"period":     strconv.FormatUint(receipt.Period, 10),
		"frames":     strconv.FormatUint(receipt.Frames, 10),
		"bytes":      strconv.FormatUint(receipt.Bytes, 10),
		"units":      strconv.FormatUint(receipt.Units, 10),
		"chain_head": jcsString(receipt.ChainHead),
	})
	return signingText(ReceiptDomain, body)
}

func SignReceipt(runID string, receipt Receipt, key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(key, ReceiptSigningText(runID, receipt)))
}

func VerifyReceipt(runID string, receipt Receipt, senderKey, receiverKey ed25519.PublicKey) (sender, receiver bool) {
	text := ReceiptSigningText(runID, receipt)
	sender = verifyText(text, receipt.SigSender, senderKey)
	receiver = receipt.SigReceiver != nil && verifyText(text, *receipt.SigReceiver, receiverKey)
	return sender, receiver
}

func signingText(domain string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(domain + "\n" + hex.EncodeToString(sum[:]))
}

func verifyText(text []byte, signature string, key ed25519.PublicKey) bool {
	if len(key) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(key, text, sig)
}

func jcsObject(fields map[string]string) []byte {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out strings.Builder
	out.WriteByte('{')
	for index, key := range keys {
		if index > 0 {
			out.WriteByte(',')
		}
		out.WriteString(jcsString(key))
		out.WriteByte(':')
		out.WriteString(fields[key])
	}
	out.WriteByte('}')
	return []byte(out.String())
}

func jcsString(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if char < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte("0123456789abcdef"[char>>4])
				out.WriteByte("0123456789abcdef"[char&0xf])
			} else {
				out.WriteRune(char)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}
