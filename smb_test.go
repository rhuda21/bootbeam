package main

import (
	"bytes"
	"net"
	"testing"
)

func TestSMB1NegotiateSelectsLegacyVistaDialect(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{srv: &smbServer{}, c: client}
	request := smb1NegotiateRequest("PC NETWORK PROGRAM 1.0", "NT LM 0.12", "SMB 2.001")
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.smb1Negotiate(request)
	}()

	response, err := readSMBFrame(server)
	if err != nil {
		t.Fatalf("read negotiate response: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("negotiate: %v", err)
	}
	if !bytes.Equal(response[:4], []byte{0xfe, 'S', 'M', 'B'}) {
		t.Fatalf("response signature = % x, want SMB2", response[:4])
	}
	if got := le16(response[12:]); got != smbCmdNegotiate {
		t.Fatalf("response command = %#x, want NEGOTIATE", got)
	}
	if got := le16(response[6:]); got != 0 {
		t.Fatalf("credit charge = %d, want 0", got)
	}
	if got := le16(response[14:]); got != 1 {
		t.Fatalf("credit response = %d, want 1", got)
	}
	if got := le16(response[smbHeaderSize+4:]); got != smbDialect201WireRevision {
		t.Fatalf("wire dialect revision = %#x, want 0x0006", got)
	}
	if got := le16(response[smbHeaderSize+56:]); got != smbHeaderSize+64 {
		t.Fatalf("security buffer offset = %d, want %d", got, smbHeaderSize+64)
	}
	if got := le16(response[smbHeaderSize+58:]); got != uint16(len(smbMechList())) {
		t.Fatalf("security buffer length = %d, want %d", got, len(smbMechList()))
	}
	if got := c.dialect; got != smbDialect201 {
		t.Fatalf("connection dialect = %#x, want %#x", got, smbDialect201)
	}
	if got := c.dialectRevision; got != smbDialect201WireRevision {
		t.Fatalf("wire dialect override = %#x, want 0x0006", got)
	}
}

func TestSMB1NegotiateKeepsModernSMB2Response(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{srv: &smbServer{}, c: client}
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.smb1Negotiate(smb1NegotiateRequest("SMB 2.002"))
	}()

	response, err := readSMBFrame(server)
	if err != nil {
		t.Fatalf("read negotiate response: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("negotiate: %v", err)
	}
	if !bytes.Equal(response[:4], []byte{0xfe, 'S', 'M', 'B'}) {
		t.Fatalf("response signature = % x, want SMB2", response[:4])
	}
	if got := le16(response[smbHeaderSize+4:]); got != smbDialect202 {
		t.Fatalf("selected dialect = %#x, want %#x", got, smbDialect202)
	}
	if got := c.dialectRevision; got != 0 {
		t.Fatalf("modern wire dialect override = %#x, want 0", got)
	}
}

func TestDirectNegotiateClearsLegacyDialectOverride(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{srv: &smbServer{}, c: client, dialectRevision: smbDialect201WireRevision}
	frame := smb2NegotiateRequestFrame([]uint16{smbDialect201}, 1, 0)
	result := c.negotiate(frame[smbHeaderSize:])
	if result.status != statusSuccess {
		t.Fatalf("negotiate status = %#x, want success", result.status)
	}
	if got := le16(result.body[4:]); got != smbDialect201 {
		t.Fatalf("direct negotiate revision = %#x, want %#x", got, smbDialect201)
	}
	if got := c.dialectRevision; got != 0 {
		t.Fatalf("wire dialect override = %#x, want 0", got)
	}
}

func TestPickDialectSupportsVista201(t *testing.T) {
	got, ok := pickDialect([]uint16{smbDialect201})
	if !ok || got != smbDialect201 {
		t.Fatalf("pickDialect = (%#x, %t), want (%#x, true)", got, ok, smbDialect201)
	}
}

func TestPickDialectSupportsVistaRTM0000(t *testing.T) {
	got, ok := pickDialect([]uint16{smbDialect200})
	if !ok || got != smbDialect200 {
		t.Fatalf("pickDialect = (%#x, %t), want (%#x, true)", got, ok, smbDialect200)
	}

	got, ok = pickDialect([]uint16{smbDialect200, smbDialect202})
	if !ok || got != smbDialect202 {
		t.Fatalf("pickDialect = (%#x, %t), want (%#x, true)", got, ok, smbDialect202)
	}
}

func TestDirectNegotiateAcceptsVistaRTM0000(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{srv: &smbServer{}, c: client}
	frame := smb2NegotiateRequestFrame([]uint16{smbDialect200}, 126, 0)
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.handleFrame(frame)
	}()

	response, err := readSMBFrame(server)
	if err != nil {
		t.Fatalf("read negotiate response: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("handle frame: %v", err)
	}
	if got := le16(response[6:]); got != 0 {
		t.Fatalf("credit charge = %d, want 0", got)
	}
	if got := le16(response[14:]); got != 1 {
		t.Fatalf("credit response = %d, want 1", got)
	}
	if got := le16(response[smbHeaderSize+4:]); got != smbDialect201WireRevision {
		t.Fatalf("direct negotiate revision = %#x, want %#x", got, smbDialect201WireRevision)
	}
	if !c.negotiated || c.dialect != smbDialect200 {
		t.Fatalf("conn state = (negotiated=%t, dialect=%#x), want (true, 0x0000)", c.negotiated, c.dialect)
	}
	if c.dialectRevision != smbDialect201WireRevision {
		t.Fatalf("wire dialect override = %#x, want %#x", c.dialectRevision, smbDialect201WireRevision)
	}
}

func TestSMB201CreditFields(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{srv: &smbServer{}, c: client}
	frame := smb2NegotiateRequestFrame([]uint16{smbDialect201}, 8, 3)
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.handleFrame(frame)
	}()

	response, err := readSMBFrame(server)
	if err != nil {
		t.Fatalf("read negotiate response: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("handle frame: %v", err)
	}
	if got := le16(response[6:]); got != 0 {
		t.Fatalf("credit charge = %d, want 0", got)
	}
	if got := le16(response[14:]); got != 1 {
		t.Fatalf("credit response = %d, want 1", got)
	}
}

func TestSMBNegotiateResponseSecurityBufferByDialect(t *testing.T) {
	tests := []struct {
		name       string
		dialect    uint16
		wantLength int
		wantOffset uint16
	}{
		{name: "Vista 2.001", dialect: smbDialect201, wantLength: len(smbMechList()), wantOffset: smbHeaderSize + 64},
		{name: "SMB 2.002", dialect: smbDialect202, wantLength: len(smbMechList()), wantOffset: smbHeaderSize + 64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &smbConn{srv: &smbServer{}, dialect: tt.dialect}
			response := c.negotiateResponse()
			if got := int(le16(response[58:])); got != tt.wantLength {
				t.Fatalf("security buffer length = %d, want %d", got, tt.wantLength)
			}
			if got := le16(response[56:]); got != tt.wantOffset {
				t.Fatalf("security buffer offset = %d, want %d", got, tt.wantOffset)
			}
			if got, want := len(response), smbHeaderSize+tt.wantLength; got != want {
				t.Fatalf("response length = %d, want %d", got, want)
			}
		})
	}
}

func smb2NegotiateRequestFrame(dialects []uint16, creditRequest, creditCharge uint16) []byte {
	frame := make([]byte, smbHeaderSize+36+2*len(dialects))
	copy(frame[:4], []byte{0xfe, 'S', 'M', 'B'})
	put16(frame[4:], smbHeaderSize)
	put16(frame[6:], creditCharge)
	put16(frame[12:], smbCmdNegotiate)
	put16(frame[14:], creditRequest)
	body := frame[smbHeaderSize:]
	put16(body[0:], 36)
	put16(body[2:], uint16(len(dialects)))
	for i, dialect := range dialects {
		put16(body[36+2*i:], dialect)
	}
	return frame
}

func smb1NegotiateRequest(dialects ...string) []byte {
	var buf []byte
	for _, dialect := range dialects {
		buf = append(buf, 0x02)
		buf = append(buf, dialect...)
		buf = append(buf, 0)
	}
	frame := make([]byte, 35+len(buf))
	copy(frame, []byte{0xff, 'S', 'M', 'B', 0x72})
	put16(frame[33:], uint16(len(buf)))
	copy(frame[35:], buf)
	return frame
}

func TestSMBSigningAdvertisedDuringNegotiation(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := &smbConn{
		srv:     &smbServer{},
		c:       client,
		dialect: smbDialect202,
	}

	negotiate := c.negotiateResponse()
	if got := le16(negotiate[2:]); got != smbSecuritySigningEnabled {
		t.Fatalf("negotiate security mode = %#x, want signing enabled", got)
	}

	body := make([]byte, 56+26)
	put32(body[4:], fsctlValidateNegotiateInfo)
	put32(body[24:], smbHeaderSize+56)
	put32(body[28:], 26)
	put16(body[56+22:], 1)
	put16(body[56+24:], smbDialect202)

	result := c.ioctl(body, 0)
	if result.status != statusSuccess {
		t.Fatalf("validate-negotiate status = %#x, want success", result.status)
	}
	if got := le16(result.body[48+20:]); got != smbSecuritySigningEnabled {
		t.Fatalf("validate-negotiate security mode = %#x, want signing enabled", got)
	}
}

func TestSMBLockReturnsSuccess(t *testing.T) {
	c := &smbConn{srv: &smbServer{}, authed: true}
	res := c.dispatch(smbCmdLock, make([]byte, 48), 1, 1, 0, &smbCtx{})
	if res.status != statusSuccess {
		t.Fatalf("LOCK status = %#x, want success", res.status)
	}
	if !bytes.Equal(res.body, smbSimple()) {
		t.Fatalf("LOCK body = % x, want % x", res.body, smbSimple())
	}
}

func TestSMBResponseFrameOnlyPadsCompound(t *testing.T) {
	body := make([]byte, 16+78) // 64+94 = 158 bytes (not a multiple of 8)
	single := smbResponseFrame(smbCmdRead, 1, 2, 3, 0, 1, smbResult{body: body}, false)
	if len(single) != smbHeaderSize+len(body) {
		t.Fatalf("single frame len = %d, want %d", len(single), smbHeaderSize+len(body))
	}
	compound := smbResponseFrame(smbCmdRead, 1, 2, 3, 0, 1, smbResult{body: body}, true)
	if len(compound)%8 != 0 {
		t.Fatalf("compound frame len = %d, want multiple of 8", len(compound))
	}
	if got := le32(compound[20:]); int(got) != len(compound) {
		t.Fatalf("compound NextCommand = %d, want %d", got, len(compound))
	}
}
