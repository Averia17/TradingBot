"""Research-owned diagnostic codes for work outside the provider subprocess."""

from enum import StrEnum


class ResearchFailureCode(StrEnum):
    JOB_INPUT_INVALID = "research_job_input_invalid"
    ARCHIVE_UNAVAILABLE = "research_archive_unavailable"
    EVIDENCE_TOO_LARGE = "research_evidence_too_large"
    RUNTIME_UNAVAILABLE = "research_runtime_unavailable"
    PROVIDER_CONFIG_INVALID = "research_provider_config_invalid"
    ATTEMPT_ENDED = "research_attempt_ended"
    RESULT_INVALID = "research_result_invalid"


class ResearchFailure(RuntimeError):
    def __init__(self, code: ResearchFailureCode):
        self.code = code
        super().__init__(code)
