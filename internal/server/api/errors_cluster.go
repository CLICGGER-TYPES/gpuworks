package api

// ErrorClusterCertificateRenewalRefused: the member asking to renew its
// certificate is no longer admitted, or its admission no longer matches the
// certificate it presented (docs/adr/0119). Retrying does not help; the
// member joins again with a new invitation.
const ErrorClusterCertificateRenewalRefused = "CLUSTER_CERTIFICATE_RENEWAL_REFUSED"
