from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class ErrorCode(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    ERROR_CODE_UNKNOWN: _ClassVar[ErrorCode]
    ERROR_CODE_RESET: _ClassVar[ErrorCode]
    ERROR_CODE_CLOSED_BEFORE_COMPLETION: _ClassVar[ErrorCode]
    ERROR_CODE_DEADLINE_EXCEEDED: _ClassVar[ErrorCode]
ERROR_CODE_UNKNOWN: ErrorCode
ERROR_CODE_RESET: ErrorCode
ERROR_CODE_CLOSED_BEFORE_COMPLETION: ErrorCode
ERROR_CODE_DEADLINE_EXCEEDED: ErrorCode

class Packet(_message.Message):
    __slots__ = ("call_start", "call_data", "call_cancel")
    CALL_START_FIELD_NUMBER: _ClassVar[int]
    CALL_DATA_FIELD_NUMBER: _ClassVar[int]
    CALL_CANCEL_FIELD_NUMBER: _ClassVar[int]
    call_start: CallStart
    call_data: CallData
    call_cancel: bool
    def __init__(self, call_start: _Optional[_Union[CallStart, _Mapping]] = ..., call_data: _Optional[_Union[CallData, _Mapping]] = ..., call_cancel: _Optional[bool] = ...) -> None: ...

class CallStart(_message.Message):
    __slots__ = ("rpc_service", "rpc_method", "data", "data_is_zero")
    RPC_SERVICE_FIELD_NUMBER: _ClassVar[int]
    RPC_METHOD_FIELD_NUMBER: _ClassVar[int]
    DATA_FIELD_NUMBER: _ClassVar[int]
    DATA_IS_ZERO_FIELD_NUMBER: _ClassVar[int]
    rpc_service: str
    rpc_method: str
    data: bytes
    data_is_zero: bool
    def __init__(self, rpc_service: _Optional[str] = ..., rpc_method: _Optional[str] = ..., data: _Optional[bytes] = ..., data_is_zero: _Optional[bool] = ...) -> None: ...

class CallData(_message.Message):
    __slots__ = ("data", "data_is_zero", "complete", "error", "error_code", "error_causes")
    DATA_FIELD_NUMBER: _ClassVar[int]
    DATA_IS_ZERO_FIELD_NUMBER: _ClassVar[int]
    COMPLETE_FIELD_NUMBER: _ClassVar[int]
    ERROR_FIELD_NUMBER: _ClassVar[int]
    ERROR_CODE_FIELD_NUMBER: _ClassVar[int]
    ERROR_CAUSES_FIELD_NUMBER: _ClassVar[int]
    data: bytes
    data_is_zero: bool
    complete: bool
    error: str
    error_code: ErrorCode
    error_causes: _containers.RepeatedScalarFieldContainer[ErrorCode]
    def __init__(self, data: _Optional[bytes] = ..., data_is_zero: _Optional[bool] = ..., complete: _Optional[bool] = ..., error: _Optional[str] = ..., error_code: _Optional[_Union[ErrorCode, str]] = ..., error_causes: _Optional[_Iterable[_Union[ErrorCode, str]]] = ...) -> None: ...
