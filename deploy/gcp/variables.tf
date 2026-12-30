variable "project" {
  type        = string
  description = "The Google Cloud project to install into. Use one of its own: some permissions cannot be limited to this installation."
}

variable "repositories" {
  type        = list(string)
  description = "GitHub repositories that may run, as OWNER/NAME. Their events and graders run next to your model keys, so name only those you trust."
  validation {
    condition     = length(var.repositories) > 0 && alltrue([for r in var.repositories : can(regex("^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$", r))])
    error_message = "Name at least one repository, each as OWNER/NAME."
  }
}

variable "name" {
  type        = string
  default     = "sandspec"
  description = "The name of this installation, at the start of the names of its parts."
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,12}[a-z0-9]$", var.name)) && !startswith(var.name, "simbox") && !strcontains("${var.name}-", "-run-")
    error_message = "Use 3 to 14 lowercase letters, digits and dashes. It cannot start with simbox or contain -run."
  }
}

variable "zone" {
  type        = string
  default     = "us-central1-a"
  description = "Where the VMs run."
  validation {
    condition     = can(regex("^[a-z]+-[a-z]+[0-9]+-[a-z]$", var.zone))
    error_message = "Name a zone, such as us-central1-a."
  }
}

variable "vm_size" {
  type        = string
  default     = "e2-medium"
  description = "The machine type for each attempt."
  validation {
    condition     = contains(["e2-medium", "e2-standard-2", "e2-standard-4", "e2-standard-8"], var.vm_size)
    error_message = "Use e2-medium, e2-standard-2, e2-standard-4 or e2-standard-8."
  }
}

variable "max_parallel" {
  type        = number
  default     = 3
  description = "The most VMs that one comparison may have at a time."
  validation {
    condition     = var.max_parallel >= 1 && var.max_parallel <= 50 && floor(var.max_parallel) == var.max_parallel
    error_message = "Use a whole number from 1 to 50."
  }
}

variable "max_hours" {
  type        = number
  default     = 12
  description = "A comparison that is still running then is stopped. Finished attempts are kept."
  validation {
    condition     = var.max_hours >= 1 && var.max_hours <= 72 && floor(var.max_hours) == var.max_hours
    error_message = "Use a whole number from 1 to 72."
  }
}

variable "keep_results_days" {
  type        = number
  default     = 0
  description = "Delete results after this many days. 0 keeps them until the installation is removed."
}

variable "starters" {
  type        = list(string)
  default     = []
  description = "Who else may start comparisons, such as user:ana@example.com. They can also reach the model keys."
}

variable "sandspec_version" {
  type        = string
  default     = "v0.4.0" # the first release that has the runner
  description = "Of the runner only. A simulation uses the sandspec version in its own go.mod."
  validation {
    condition     = can(regex("^(v[0-9]+\\.[0-9]+\\.[0-9]+[0-9A-Za-z.-]*|[0-9a-f]{40})$", var.sandspec_version))
    error_message = "Use a version such as v0.4.0, or a full commit hash."
  }
}
