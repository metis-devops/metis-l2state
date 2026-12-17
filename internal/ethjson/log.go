package ethjson

import (
	"io"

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

var decodeLog = objectDecoder(logFieldNames, nil)

// DecodeLog reads one historical log, requiring even zero-valued positions and
// removed:false. Provider extensions are validated but do not affect the log.
func DecodeLog(r io.Reader, log *types.Log) error {
	decoded := struct {
		Log       logFields                 `json:",embed"`
		Timestamp *hexutil.Uint64           `json:"blockTimestamp"`
		Extra     map[string]discardedField `json:",embed"`
	}{Log: logFields(*log)}
	if err := decodeLog(r, &decoded); err != nil {
		return err
	}
	if decoded.Timestamp != nil {
		decoded.Log.BlockTimestamp = uint64(*decoded.Timestamp)
	}
	*log = types.Log(decoded.Log)
	return nil
}
