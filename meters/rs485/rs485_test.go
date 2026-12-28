package rs485

import (
	"errors"
	"fmt"
	"testing"

	"github.com/grid-x/modbus"
	"github.com/stretchr/testify/assert"
	. "github.com/volkszaehler/mbmd/meters"
)

// testProducer reads one register per measurement
type testProducer struct {
	ops []Operation
}

func (p *testProducer) Description() string  { return "test" }
func (p *testProducer) Produce() []Operation { return p.ops }
func (p *testProducer) Probe() Operation     { return p.ops[0] }
func newTestOp(iec Measurement, opcode uint16) Operation {
	return Operation{
		FuncCode:  ReadHoldingReg,
		OpCode:    opcode,
		ReadLen:   1,
		IEC61850:  iec,
		Transform: RTUUint16ToFloat64,
	}
}

// testBlockProducer additionally allows block reads
type testBlockProducer struct {
	testProducer
	maxLen, maxGap uint16
}

func (p *testBlockProducer) MaxBlockLen() uint16 { return p.maxLen }
func (p *testBlockProducer) MaxBlockGap() uint16 { return p.maxGap }

// testClient answers every register with its own address, unless an error is
// configured for one of the requested registers
type testClient struct {
	modbus.Client
	errors   map[uint16]error
	reads    map[uint16]int // requests by start address
	requests int
}

func newTestClient(errs map[uint16]error) *testClient {
	if errs == nil {
		errs = make(map[uint16]error)
	}
	return &testClient{errors: errs, reads: make(map[uint16]int)}
}

func (c *testClient) ReadHoldingRegisters(address, quantity uint16) ([]byte, error) {
	c.requests++
	c.reads[address]++

	b := make([]byte, 0, 2*quantity)
	for reg := address; reg < address+quantity; reg++ {
		if err, ok := c.errors[reg]; ok {
			return nil, err
		}
		b = append(b, byte(reg>>8), byte(reg))
	}
	return b, nil
}

func newTestDevice(ops ...Operation) *RS485 {
	return newDevice("test", &testProducer{ops: ops})
}

func newTestBlockDevice(maxLen, maxGap uint16, ops ...Operation) *RS485 {
	return newDevice("test", &testBlockProducer{testProducer: testProducer{ops: ops}, maxLen: maxLen, maxGap: maxGap})
}

var rejected = &modbus.Error{FunctionCode: 0x83, ExceptionCode: modbus.ExceptionCodeIllegalDataAddress}

func values(res []MeasurementResult) map[Measurement]float64 {
	m := make(map[Measurement]float64)
	for _, r := range res {
		m[r.Measurement] = r.Value
	}
	return m
}

func TestQuerySkipsRejectedRegister(t *testing.T) {
	d := newTestDevice(
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 2),
		newTestOp(VoltageL3, 3),
	)
	client := newTestClient(map[uint16]error{2: rejected})

	// a rejected register does not fail the query, the other values are still read
	for i := 1; i <= maxOpFailures; i++ {
		res, err := d.Query(client)
		assert.NoError(t, err)
		assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL3: 3}, values(res), "run %d", i)
	}

	// after maxOpFailures rejections the register is no longer read
	assert.True(t, d.disabled[keyOf(newTestOp(VoltageL2, 2))])
	for i := 0; i < 3; i++ {
		res, err := d.Query(client)
		assert.NoError(t, err)
		assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL3: 3}, values(res))
	}
	assert.Equal(t, maxOpFailures, client.reads[2])
	assert.Equal(t, maxOpFailures+3, client.reads[1])
}

func TestQueryResetsFailuresOnSuccess(t *testing.T) {
	op := newTestOp(VoltageL1, 1)
	d := newTestDevice(op, newTestOp(VoltageL2, 2))
	client := newTestClient(map[uint16]error{1: rejected})

	// fewer than maxOpFailures rejections, then a successful read
	for i := 1; i < maxOpFailures; i++ {
		_, err := d.Query(client)
		assert.NoError(t, err)
	}
	delete(client.errors, 1)
	_, err := d.Query(client)
	assert.NoError(t, err)

	// a later rejection starts counting from zero again
	client.errors[1] = rejected
	for i := 1; i < maxOpFailures; i++ {
		_, err := d.Query(client)
		assert.NoError(t, err)
	}
	assert.False(t, d.disabled[keyOf(op)])
}

func TestQueryFailsOnTransientError(t *testing.T) {
	d := newTestDevice(newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
	client := newTestClient(map[uint16]error{
		2: &modbus.Error{FunctionCode: 0x83, ExceptionCode: modbus.ExceptionCodeServerDeviceBusy},
	})

	// a busy device fails the query like before, so the handler retries
	// and eventually marks the device offline
	for range 2 * maxOpFailures {
		_, err := d.Query(client)
		assert.Error(t, err)
	}
	assert.Empty(t, d.disabled)
}

func TestQuerySkipsUnansweredRegister(t *testing.T) {
	for name, noAnswer := range map[string]error{
		"timeout": errors.New("serial: timeout"),
		"gateway": &modbus.Error{FunctionCode: 0x83, ExceptionCode: modbus.ExceptionCodeGatewayTargetDeviceFailedToRespond},
	} {
		t.Run(name, func(t *testing.T) {
			d := newTestDevice(newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2), newTestOp(VoltageL3, 3), newTestOp(CurrentL1, 4))
			client := newTestClient(map[uint16]error{2: noAnswer, 3: noAnswer})

			// both registers are skipped within the tries the handler makes, the
			// others are still read
			failed, res := queryUntilOK(t, d, client, maxBlockTimeouts)
			assert.Equal(t, maxBlockTimeouts-1, failed)
			assert.Equal(t, map[Measurement]float64{VoltageL1: 1, CurrentL1: 4}, values(res))
			assert.Len(t, d.disabled, 2)
			assert.Equal(t, maxBlockTimeouts+1, client.reads[2])
			assert.Equal(t, maxBlockTimeouts+1, client.reads[3])

			_, res = queryUntilOK(t, d, client, 1)
			assert.Len(t, res, 2)
			assert.Equal(t, maxBlockTimeouts+1, client.reads[2])
		})
	}
}

func TestQueryKeepsRegistersWhenOffline(t *testing.T) {
	d := newTestDevice(newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
	client := newTestClient(nil)

	// the device goes off after the first register was read, so the query keeps
	// failing on the second one
	d.next = 1
	d.plan = d.buildPlan()
	client.errors[1] = errors.New("serial: timeout")
	client.errors[2] = errors.New("serial: timeout")
	for range 5 * maxBlockTimeouts {
		_, err := d.Query(client)
		assert.Error(t, err)
	}
	assert.Empty(t, d.disabled)
}

func TestQueryAllRegistersRejected(t *testing.T) {
	d := newTestDevice(newTestOp(VoltageL1, 1))
	client := newTestClient(map[uint16]error{1: rejected})

	for i := 0; i < maxOpFailures; i++ {
		_, err := d.Query(client)
		assert.NoError(t, err)
	}

	_, err := d.Query(client)
	assert.Error(t, err)
	assert.Equal(t, maxOpFailures, client.reads[1])
}

func TestBuildPlan(t *testing.T) {
	op32 := func(iec Measurement, opcode uint16) Operation {
		op := newTestOp(iec, opcode)
		op.ReadLen = 2
		return op
	}
	input := newTestOp(Frequency, 3)
	input.FuncCode = ReadInputReg

	d := newTestBlockDevice(10, 2,
		op32(VoltageL1, 1), // 1-2
		newTestOp(VoltageL2, 3),
		op32(VoltageL3, 6),       // gap of 2 after 3, block 1-7
		newTestOp(Voltage, 10),   // gap of 2 after 7, but block would be 10 registers: 1-10
		newTestOp(CurrentL1, 11), // block would exceed 10 registers
		newTestOp(CurrentL2, 15), // gap of 3, new block
		input,                    // other function code, own block
	)

	var blocks []string
	for _, b := range d.buildPlan() {
		blocks = append(blocks, b.String())
	}
	assert.Equal(t, []string{
		"holding registers 0x0001-0x000A",
		"holding registers 0x000B-0x000B",
		"holding registers 0x000F-0x000F",
		"input registers 0x0003-0x0003",
	}, blocks)

	// without BlockProducer every operation is read on its own
	assert.Len(t, newTestDevice(newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2)).buildPlan(), 2)
}

func TestQueryBlocks(t *testing.T) {
	op32 := newTestOp(Power, 4)
	op32.ReadLen = 2
	op32.Transform = RTUUint32ToFloat64

	d := newTestBlockDevice(100, 0,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 2),
		newTestOp(VoltageL3, 3),
		op32,
		newTestOp(CurrentL1, 20),
	)
	client := newTestClient(nil)

	res, err := d.Query(client)
	assert.NoError(t, err)
	assert.Equal(t, 2, client.requests)
	assert.Equal(t, map[Measurement]float64{
		VoltageL1: 1, VoltageL2: 2, VoltageL3: 3,
		Power:     4<<16 | 5,
		CurrentL1: 20,
	}, values(res))
}

func TestQuerySplitsRejectedBlock(t *testing.T) {
	// register 2 lies in a gap and the device does not support it
	d := newTestBlockDevice(100, 5,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 3),
		newTestOp(VoltageL3, 4),
	)
	client := newTestClient(map[uint16]error{2: rejected})

	// the block read is rejected, so this run returns nothing but does not fail
	res, err := d.Query(client)
	assert.NoError(t, err)
	assert.Empty(t, res)

	// from now on the operations are read on their own
	for i := 0; i < 3; i++ {
		client.requests = 0
		res, err = d.Query(client)
		assert.NoError(t, err)
		assert.Equal(t, 3, client.requests)
		assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL2: 3, VoltageL3: 4}, values(res))
	}
}

func TestQueryDisablesUnsupportedOpInBlock(t *testing.T) {
	d := newTestBlockDevice(100, 0,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 2),
		newTestOp(VoltageL3, 3),
	)
	client := newTestClient(map[uint16]error{2: rejected})

	// first run splits the block, then VoltageL2 is rejected maxOpFailures times
	for i := 0; i < 1+maxOpFailures; i++ {
		_, err := d.Query(client)
		assert.NoError(t, err)
	}
	assert.True(t, d.disabled[keyOf(newTestOp(VoltageL2, 2))])

	// the remaining operations are read on their own, without VoltageL2
	client.requests = 0
	res, err := d.Query(client)
	assert.NoError(t, err)
	assert.Equal(t, 2, client.requests)
	assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL3: 3}, values(res))
}

func TestQueryRetriesBlockAfterTransientError(t *testing.T) {
	d := newTestBlockDevice(100, 0,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 2),
		newTestOp(CurrentL1, 10),
	)
	client := newTestClient(map[uint16]error{10: errors.New("serial: timeout")})

	res, err := d.Query(client)
	assert.Error(t, err)
	assert.Len(t, res, 2)

	// the next run starts with the block that failed
	delete(client.errors, 10)
	client.reads = make(map[uint16]int)
	res, err = d.Query(client)
	assert.NoError(t, err)
	assert.Len(t, res, 3)
	assert.Equal(t, 1, client.reads[10])
	assert.Empty(t, d.single)
}

// silentClient is a device that does not answer reads it cannot serve, instead
// of rejecting them
type silentClient struct {
	*testClient
	maxLen  uint16          // longest read that is answered
	unknown map[uint16]bool // registers that are not answered
	offline bool
}

func (c *silentClient) ReadHoldingRegisters(address, quantity uint16) ([]byte, error) {
	silent := c.offline || quantity > c.maxLen
	for reg := address; reg < address+quantity; reg++ {
		silent = silent || c.unknown[reg]
	}
	if silent {
		c.requests++
		return nil, errors.New("serial: timeout")
	}
	return c.testClient.ReadHoldingRegisters(address, quantity)
}

// queryUntilOK queries like the handler does and returns the number of failed tries
func queryUntilOK(t *testing.T, d *RS485, client modbus.Client, tries int) (failed int, res []MeasurementResult) {
	t.Helper()
	for ; failed < tries; failed++ {
		res, err := d.Query(client)
		if err == nil {
			return failed, res
		}
	}
	t.Fatalf("no successful query in %d tries", tries)
	return failed, nil
}

func TestQueryShortensUnansweredBlocks(t *testing.T) {
	// two blocks of 40 registers, the device answers up to 12
	var ops []Operation
	want := make(map[Measurement]float64)
	for i := range uint16(80) {
		iec, opcode := Measurement(i+1), i+100
		if i >= 40 {
			opcode += 100
		}
		ops = append(ops, newTestOp(iec, opcode))
		want[iec] = float64(opcode)
	}

	d := newTestBlockDevice(40, 0, ops...)
	client := &silentClient{testClient: newTestClient(nil), maxLen: 12}
	assert.Len(t, d.buildPlan(), 2)

	// solved within the tries the handler makes before the device goes offline
	failed, res := queryUntilOK(t, d, client, maxBlockTimeouts)
	assert.Equal(t, maxBlockTimeouts-1, failed)
	assert.Equal(t, want, values(res))
	assert.Equal(t, uint16(10), d.blockLimit)
	assert.Empty(t, d.single)

	// from now on 4 blocks of 10 registers each, for both ranges
	client.requests = 0
	_, res = queryUntilOK(t, d, client, 1)
	assert.Equal(t, want, values(res))
	assert.Equal(t, 8, client.requests)
}

func TestQuerySplitsUnansweredBlock(t *testing.T) {
	// register 2 lies in a gap and is not answered, so no shorter block works.
	// The second block is fine and has to stay a block.
	d := newTestBlockDevice(10, 2,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 3),
		newTestOp(CurrentL1, 20),
		newTestOp(CurrentL2, 21),
	)
	client := &silentClient{testClient: newTestClient(nil), maxLen: 100, unknown: map[uint16]bool{2: true}}

	_, res := queryUntilOK(t, d, client, maxBlockTimeouts)
	assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL2: 3, CurrentL1: 20, CurrentL2: 21}, values(res))
	assert.Zero(t, d.blockLimit)

	client.requests = 0
	_, _ = queryUntilOK(t, d, client, 1)
	assert.Equal(t, 3, client.requests)
}

func TestQueryKeepsBlocksWhenOffline(t *testing.T) {
	d := newTestBlockDevice(10, 0, newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
	client := &silentClient{testClient: newTestClient(nil), maxLen: 100, offline: true}

	// a device that is off must not lose its blocks, however long it takes
	for range 5 * maxBlockTimeouts {
		_, err := d.Query(client)
		assert.Error(t, err)
	}
	assert.Zero(t, d.blockLimit)
	assert.Empty(t, d.single)

	client.offline = false
	client.requests = 0
	_, res := queryUntilOK(t, d, client, 1)
	assert.Len(t, res, 2)
	assert.Equal(t, 1, client.requests)
}

func TestQueryKeepsBlocksAfterGlitches(t *testing.T) {
	d := newTestBlockDevice(10, 0, newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
	client := newTestClient(nil)

	// fewer than maxBlockTimeouts in a row never change the blocks, no matter how often
	for range 10 {
		client.errors[1] = errors.New("serial: timeout")
		for range maxBlockTimeouts - 1 {
			_, err := d.Query(client)
			assert.Error(t, err)
		}
		delete(client.errors, 1)
		_, err := d.Query(client)
		assert.NoError(t, err)
	}
	assert.Zero(t, d.blockLimit)
	assert.Empty(t, d.single)
}

func TestQuerySkipsUnansweredRange(t *testing.T) {
	// no register of the second block is answered, not even the first one
	d := newTestBlockDevice(10, 0,
		newTestOp(VoltageL1, 1),
		newTestOp(VoltageL2, 2),
		newTestOp(CurrentL1, 20),
		newTestOp(CurrentL2, 21),
		newTestOp(CurrentL3, 22),
	)
	client := &silentClient{
		testClient: newTestClient(nil),
		maxLen:     100,
		unknown:    map[uint16]bool{20: true, 21: true, 22: true},
	}

	// solved within the tries the handler makes before the device goes offline
	_, res := queryUntilOK(t, d, client, maxBlockTimeouts)
	assert.Equal(t, map[Measurement]float64{VoltageL1: 1, VoltageL2: 2}, values(res))
	assert.Len(t, d.disabled, 3)
	assert.Zero(t, d.blockLimit)

	// the first block is still read at once
	client.requests = 0
	_, _ = queryUntilOK(t, d, client, 1)
	assert.Equal(t, 1, client.requests)
}

// returningClient is off for a number of reads
type returningClient struct {
	*testClient
	off int
}

func (c *returningClient) ReadHoldingRegisters(address, quantity uint16) ([]byte, error) {
	if c.off > 0 {
		c.off--
		return nil, errors.New("serial: timeout")
	}
	return c.testClient.ReadHoldingRegisters(address, quantity)
}

func TestQueryKeepsPlanWhenDeviceReturns(t *testing.T) {
	// the device comes back at any point, in particular between the last missing
	// answer and the check whether the device is there
	for off := range 5 * maxBlockTimeouts {
		blocks := newTestBlockDevice(10, 0, newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
		_, res := queryUntilOK(t, blocks, &returningClient{newTestClient(nil), off}, off+1)
		assert.Len(t, res, 2)
		assert.Zero(t, blocks.blockLimit, "off for %d reads", off)
		assert.Empty(t, blocks.single, "off for %d reads", off)

		single := newTestDevice(newTestOp(VoltageL1, 1), newTestOp(VoltageL2, 2))
		single.plan, single.next = single.buildPlan(), 1
		_, res = queryUntilOK(t, single, &returningClient{newTestClient(nil), off}, off+1)
		assert.Len(t, res, 2)
		assert.Empty(t, single.disabled, "off for %d reads", off)
	}
}

// identityClient serves fixed responses by start address
type identityClient struct {
	testClient
	data map[uint16][]byte
}

func (c *identityClient) ReadHoldingRegisters(address, quantity uint16) ([]byte, error) {
	if b, ok := c.data[address]; ok {
		c.reads[address]++
		if err, ok := c.errors[address]; ok {
			return nil, err
		}
		return b, nil
	}
	return c.testClient.ReadHoldingRegisters(address, quantity)
}

type testIdentityProducer struct {
	testProducer
}

func (p *testIdentityProducer) Identity() []IdentityOperation {
	return []IdentityOperation{
		{FuncCode: ReadHoldingReg, OpCode: 0x1000, ReadLen: 1, Apply: func(b []byte, desc *DeviceDescriptor) {
			desc.Serial = fmt.Sprintf("%X", b)
		}},
		{FuncCode: ReadHoldingReg, OpCode: 0x2000, ReadLen: 1, Apply: func(b []byte, desc *DeviceDescriptor) {
			desc.Version = fmt.Sprintf("%X", b)
		}},
	}
}

func TestQueryReadsIdentityOnce(t *testing.T) {
	d := newDevice("test", &testIdentityProducer{testProducer{ops: []Operation{newTestOp(VoltageL1, 1)}}})
	client := &identityClient{
		testClient: *newTestClient(map[uint16]error{0x2000: errors.New("serial: timeout")}),
		data:       map[uint16][]byte{0x1000: {0x12, 0x34}, 0x2000: {0x03, 0x01}},
	}

	// the identity is read with the first query, a timeout does not fail the query
	res, err := d.Query(client)
	assert.NoError(t, err)
	assert.Len(t, res, 1)
	assert.Equal(t, "1234", d.Descriptor().Serial)
	assert.Equal(t, "", d.Descriptor().Version)
	assert.Equal(t, "test", d.Descriptor().Model)

	// only the failed part is read again
	delete(client.errors, 0x2000)
	_, err = d.Query(client)
	assert.NoError(t, err)
	assert.Equal(t, "0301", d.Descriptor().Version)

	_, err = d.Query(client)
	assert.NoError(t, err)
	assert.Equal(t, 1, client.reads[0x1000])
	assert.Equal(t, 2, client.reads[0x2000])
}

func TestQueryIdentityRejected(t *testing.T) {
	d := newDevice("test", &testIdentityProducer{testProducer{ops: []Operation{newTestOp(VoltageL1, 1)}}})
	client := &identityClient{
		testClient: *newTestClient(map[uint16]error{0x1000: rejected, 0x2000: rejected}),
		data:       map[uint16][]byte{0x1000: {0x12, 0x34}, 0x2000: {0x03, 0x01}},
	}

	// a rejected identity is not read again and does not affect the query
	for i := 0; i < 3; i++ {
		res, err := d.Query(client)
		assert.NoError(t, err)
		assert.Len(t, res, 1)
	}
	assert.Equal(t, 1, client.reads[0x1000])
	assert.Equal(t, "", d.Descriptor().Serial)
}

func TestQueryReadsIdentityOfLateDevice(t *testing.T) {
	d := newDevice("test", &testIdentityProducer{testProducer{ops: []Operation{newTestOp(VoltageL1, 1)}}})
	client := &identityClient{
		testClient: *newTestClient(map[uint16]error{
			1:      errors.New("serial: timeout"),
			0x1000: errors.New("serial: timeout"),
			0x2000: errors.New("serial: timeout"),
		}),
		data: map[uint16][]byte{0x1000: {0x12, 0x34}, 0x2000: {0x03, 0x01}},
	}

	// the device is off for longer than the identity would be retried
	for range 5 * maxOpFailures {
		_, err := d.Query(client)
		assert.Error(t, err)
	}
	assert.Zero(t, client.reads[0x1000], "no tries are used up while the device is off")

	// the identity is read as soon as the device answers
	clear(client.errors)
	_, err := d.Query(client)
	assert.NoError(t, err)
	assert.Equal(t, "1234", d.Descriptor().Serial)
	assert.Equal(t, "0301", d.Descriptor().Version)
}

func TestQueryIdentityGivesUpAfterTimeouts(t *testing.T) {
	d := newDevice("test", &testIdentityProducer{testProducer{ops: []Operation{newTestOp(VoltageL1, 1)}}})
	client := &identityClient{
		testClient: *newTestClient(map[uint16]error{0x2000: errors.New("serial: timeout")}),
		data:       map[uint16][]byte{0x1000: {0x12, 0x34}, 0x2000: {0x03, 0x01}},
	}

	for i := 0; i < 2*maxOpFailures; i++ {
		res, err := d.Query(client)
		assert.NoError(t, err)
		assert.Len(t, res, 1)
	}

	// the version timed out on every try and is not read after maxOpFailures tries
	assert.Equal(t, maxOpFailures, client.reads[0x2000])
	assert.Equal(t, "1234", d.Descriptor().Serial)
	assert.Empty(t, d.failures)
}

func TestReadDetailsReplacesPreviousDevice(t *testing.T) {
	d := newDevice("test", &testIdentityProducer{testProducer{ops: []Operation{newTestOp(VoltageL1, 1)}}})

	// first device on the bus
	first := &identityClient{
		testClient: *newTestClient(nil),
		data:       map[uint16][]byte{0x1000: {0x11, 0x11}, 0x2000: {0x01, 0x00}},
	}
	d.ReadDetails(first)
	assert.Equal(t, "1111", d.Descriptor().Serial)
	assert.Equal(t, "0100", d.Descriptor().Version)

	// second device with the same type, it does not support the version
	second := &identityClient{
		testClient: *newTestClient(map[uint16]error{0x2000: rejected}),
		data:       map[uint16][]byte{0x1000: {0x22, 0x22}, 0x2000: {0x02, 0x00}},
	}
	d.ReadDetails(second)
	assert.Equal(t, "2222", d.Descriptor().Serial)
	assert.Equal(t, "", d.Descriptor().Version, "no version left over from the first device")
}
