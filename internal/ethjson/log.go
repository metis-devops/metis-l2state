package ethjson

import (
	"encoding/json/v2"
	"io"
	"maps"
	"sync"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type logFields types.Log

// logFieldNames lists the log fields: required (true) or optional (false).
var logFieldNames = objectFields{
	"address": true, "topics": true, "data": true, "blockNumber": true,
	"blockHash": true, "transactionHash": true, "transactionIndex": true,
	"logIndex": true, "removed": true, "blockTimestamp": false,
}

// logDecoder is the state of one log decode. Its field table, and the options
// whose callbacks observe that table, are built once and reset for every log.
type logDecoder struct {
	fields  objectFields
	options json.Options
}

var logDecoders = sync.Pool{New: func() any {
	d := &logDecoder{fields: make(objectFields, len(logFieldNames))}
	d.options = json.WithUnmarshalers(json.JoinUnmarshalers(d.fields.unmarshalers(), hexUnmarshalers))
	return d
}}

// DecodeLog reads one historical log, requiring even zero-valued positions and
// removed:false. Provider extensions are validated but do not affect the log.
func DecodeLog(r io.Reader, log *types.Log) error {
	d := logDecoders.Get().(*logDecoder)
	defer logDecoders.Put(d)
	maps.Copy(d.fields, logFieldNames)
	decoded := struct {
		Log       logFields                 `json:",embed"`
		Timestamp *hexutil.Uint64           `json:"blockTimestamp"`
		Extra     map[string]discardedField `json:",embed"`
	}{Log: logFields(*log)}
	if err := json.UnmarshalRead(r, &decoded, d.options); err != nil {
		return err
	}
	if err := d.fields.check(); err != nil {
		return err
	}
	if decoded.Timestamp != nil {
		decoded.Log.BlockTimestamp = uint64(*decoded.Timestamp)
	}
	*log = types.Log(decoded.Log)
	return nil
}
