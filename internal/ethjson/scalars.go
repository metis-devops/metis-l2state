package ethjson

import (
	"encoding/json/v2"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// Give geth the original token, including any escapes. Re-entering the JSON
// decoder for a scalar would also run the enclosing field checks a second time.
var hexUnmarshalers = json.JoinUnmarshalers(
	json.UnmarshalFunc(func(raw []byte, value *big.Int) error {
		return (*hexutil.Big)(value).UnmarshalJSON(raw)
	}),
	json.UnmarshalFunc(func(raw []byte, value *uint64) error {
		return (*hexutil.Uint64)(value).UnmarshalJSON(raw)
	}),
	json.UnmarshalFunc(func(raw []byte, value *uint) error {
		return (*hexutil.Uint)(value).UnmarshalJSON(raw)
	}),
	json.UnmarshalFunc(func(raw []byte, value *[]byte) error {
		return (*hexutil.Bytes)(value).UnmarshalJSON(raw)
	}),
)
