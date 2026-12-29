package actionrun

type DecodeError = decodeError

func (err *decodeError) Path() string { return err.path }

func DecodeStrictMsgpack(data []byte) (any, error) { return decodeStrictMsgpack(data) }

func EncodeMsgpack(value any) []byte { return encodeMsgpack(nil, value) }

func FromJSON(value any) (any, error) { return fromJSON(value) }

func JSONSize(value any) int { return jsonSize(value) }

func NestsDeeperThan(value any, max int) bool { return nestsDeeperThan(value, max) }
