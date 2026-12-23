package messages

// Registering a model from a repository or from an HTTP directory, and
// changing the source id of a registered one.
const (
	// ErrorModelSourceIDRequired: a registration names no repository, and the
	// directory it is of suggests no id.
	ErrorModelSourceIDRequired = "MODEL_SOURCE_ID_REQUIRED"
	// ErrorModelAlreadyRegistered: the model {id}, called {name}, already has
	// the identity a registration asks for.
	ErrorModelAlreadyRegistered = "MODEL_ALREADY_REGISTERED"
	// ErrorQuickRegisterFieldsRequired: a quick registration names no source
	// or no repository.
	ErrorQuickRegisterFieldsRequired = "QUICK_REGISTER_FIELDS_REQUIRED"
	// ErrorQuickRegisterSourceUnsupported: a quick registration takes a
	// repository of a public hub, not one of {source}.
	ErrorQuickRegisterSourceUnsupported = "QUICK_REGISTER_SOURCE_UNSUPPORTED"

	// ErrorModelSourceURLRequired: a model served from an HTTP directory is
	// registered by the directory's URL, and none was given.
	ErrorModelSourceURLRequired = "MODEL_SOURCE_URL_REQUIRED"
	// ErrorModelSourceURLInvalid: the directory URL is no absolute HTTP or
	// HTTPS one, or embeds credentials.
	ErrorModelSourceURLInvalid = "MODEL_SOURCE_URL_INVALID"
	// ErrorHTTPDirectoryUnreachable: the directory at {url} could not be read.
	ErrorHTTPDirectoryUnreachable = "HTTP_DIRECTORY_UNREACHABLE"
	// ErrorHTTPDirectoryNotAModel: the directory at {url} lists no files, or
	// its config.json does not parse.
	ErrorHTTPDirectoryNotAModel = "HTTP_DIRECTORY_NOT_A_MODEL"
	// ErrorHTTPDirectoryTooLarge: the directory at {url} has more files or
	// levels than are listed.
	ErrorHTTPDirectoryTooLarge = "HTTP_DIRECTORY_TOO_LARGE"

	// ErrorModelSourceIDInvalid: a source id cannot be stored ({detail}).
	ErrorModelSourceIDInvalid = "MODEL_SOURCE_ID_INVALID"
	// ErrorModelSourceIDFixed: the source id of a model from a public
	// repository is the repository, and cannot be changed.
	ErrorModelSourceIDFixed = "MODEL_SOURCE_ID_FIXED"
	// ErrorModelSourceIDTaken: the model {model_id} has the source id.
	ErrorModelSourceIDTaken = "MODEL_SOURCE_ID_TAKEN"
	// ErrorModelTransferActive: a copy, download or removal of the model's
	// files is in progress.
	ErrorModelTransferActive = "MODEL_TRANSFER_ACTIVE"
)
