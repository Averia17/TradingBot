"""Job wire models shared by the provider worker and historical evaluation."""

from typing import Annotated, Literal, Self
from uuid import UUID

from pydantic import Field, model_validator

from tradingbot.contracts import Contract, PortfolioSnapshot, Symbol
from tradingbot.security_identity import SecurityBinding
from tradingbot.snapshots import ArchiveReference

Identifier = Annotated[str, Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")]


class DataManifest(Contract):
    ref: Annotated[str, Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,511}$")]
    sha256: Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]


class ResearchJob(Contract):
    job_schema_version: Literal["0.1"]
    job_id: UUID
    portfolio: PortfolioSnapshot
    requested_symbols: Annotated[list[Symbol], Field(min_length=1, max_length=100)]
    data_manifest: DataManifest
    policy_version: Identifier
    max_llm_calls: Annotated[int, Field(strict=True, ge=1, le=64)]


class IdentityResearchJob(ResearchJob):
    job_schema_version: Literal["0.2"]
    identity_registry: ArchiveReference
    security_bindings: Annotated[list[SecurityBinding], Field(min_length=1, max_length=100)]

    @model_validator(mode="after")
    def covers_symbols(self) -> Self:
        if [binding.symbol for binding in self.security_bindings] != self.requested_symbols:
            raise ValueError("security bindings must match requested symbols in order")
        if len({binding.security_id for binding in self.security_bindings}) != len(self.security_bindings):
            raise ValueError("requested symbols must identify distinct securities")
        return self
