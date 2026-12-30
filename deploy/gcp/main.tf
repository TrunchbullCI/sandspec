# sandspec: compares coding agents on throwaway VMs in this project. Nothing in
# it runs between comparisons. NOT YET TESTED ON GOOGLE CLOUD.

terraform {
  # Infrastructure Manager uses 1.5.7 unless told otherwise.
  required_version = ">= 1.5.7"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
  }
}

provider "google" {
  project = var.project
  region  = local.region
  zone    = var.zone
}

locals {
  region    = regex("^(.*)-[a-z]$", var.zone)[0]
  role_name = replace(var.name, "-", "_")
  instances = "projects/${var.project}/zones/${var.zone}/instances"
  disks     = "projects/${var.project}/zones/${var.zone}/disks"
  image     = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2604-lts-amd64"
}

resource "google_project_service" "needed" {
  for_each           = toset(["compute", "iam", "secretmanager", "storage"])
  service            = "${each.key}.googleapis.com"
  disable_on_destroy = false
}

# The network. A new network accepts nothing until a rule says so. Both kinds of
# VM have a public address, because a NAT gateway would cost more.

resource "google_compute_network" "main" {
  name                    = var.name
  auto_create_subnetworks = false
  depends_on              = [google_project_service.needed]
}

resource "google_compute_subnetwork" "main" {
  name                     = var.name
  region                   = local.region
  network                  = google_compute_network.main.id
  ip_cidr_range            = "10.71.0.0/24"
  private_ip_google_access = true
}

resource "google_compute_firewall" "ssh_from_runner" {
  name        = "${var.name}-ssh-from-runner"
  description = "An attempt's VM accepts SSH from the runner, and nothing else from anywhere"
  network     = google_compute_network.main.id
  direction   = "INGRESS"
  source_tags = ["${var.name}-runner"]
  target_tags = ["${var.name}-vm"]
  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

resource "google_compute_firewall" "runner_out" {
  name               = "${var.name}-runner-out"
  description        = "The runner uses HTTPS, and HTTP for Ubuntu's packages"
  network            = google_compute_network.main.id
  direction          = "EGRESS"
  priority           = 900
  destination_ranges = ["0.0.0.0/0"]
  target_tags        = ["${var.name}-runner"]
  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
}

resource "google_compute_firewall" "runner_to_vms" {
  name               = "${var.name}-runner-to-vms"
  description        = "The runner uses SSH to the VMs"
  network            = google_compute_network.main.id
  direction          = "EGRESS"
  priority           = 900
  destination_ranges = [google_compute_subnetwork.main.ip_cidr_range]
  target_tags        = ["${var.name}-runner"]
  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

resource "google_compute_firewall" "runner_nothing_else" {
  name               = "${var.name}-runner-nothing-else"
  description        = "The runner reaches nothing else"
  network            = google_compute_network.main.id
  direction          = "EGRESS"
  priority           = 1000
  destination_ranges = ["0.0.0.0/0"]
  target_tags        = ["${var.name}-runner"]
  deny {
    protocol = "all"
  }
}

# Every attempt's VM starts from this. It has no service account, so nothing on
# it can act in the project. The library sets its end of life and first boot.
resource "google_compute_instance_template" "vm" {
  name_prefix  = "${var.name}-vm-"
  description  = "A VM for one sandspec attempt"
  machine_type = var.vm_size
  tags         = ["${var.name}-vm"]
  labels       = { sandspec-stack = var.name }
  disk {
    source_image = local.image
    boot         = true
    auto_delete  = true
    disk_type    = "pd-balanced"
    disk_size_gb = 20
  }
  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    access_config {}
  }
  lifecycle {
    create_before_destroy = true
  }
}

# One of these starts for each comparison. runner.sh deletes it when the
# comparison is over. If that fails, Google Cloud does at its time limit.
resource "google_compute_instance_template" "runner" {
  name_prefix  = "${var.name}-runner-"
  description  = "Plays one sandspec comparison"
  machine_type = "e2-medium"
  tags         = ["${var.name}-runner"]
  labels       = { sandspec-stack = var.name }
  disk {
    source_image = local.image
    boot         = true
    auto_delete  = true
    disk_type    = "pd-balanced"
    disk_size_gb = 20
  }
  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    access_config {}
  }
  service_account {
    email  = google_service_account.runner.email
    scopes = ["cloud-platform"]
  }
  scheduling {
    automatic_restart           = false
    instance_termination_action = "DELETE"
    max_run_duration {
      seconds = (var.max_hours + 1) * 3600
    }
  }
  metadata = {
    block-project-ssh-keys = "TRUE"
    serial-port-enable     = "FALSE"
    startup-script         = file("${path.module}/runner.sh")
    sandspec = join("\n", [
      "SANDSPEC_CLOUD=gcp",
      "SANDSPEC_VERSION=${var.sandspec_version}",
      "SANDSPEC_PROJECT=${var.project}",
      "SANDSPEC_ZONE=${var.zone}",
      "SANDSPEC_REPOSITORIES=${join(",", var.repositories)}",
      "SANDSPEC_BUCKET=${google_storage_bucket.results.name}",
      "SANDSPEC_SECRET=${google_secret_manager_secret.keys.secret_id}",
      "SANDSPEC_TEMPLATE=${google_compute_instance_template.vm.name}",
      "SANDSPEC_SIZE=${var.vm_size}",
      "SANDSPEC_MAX_PARALLEL=${var.max_parallel}",
      "SANDSPEC_MAX_HOURS=${var.max_hours}",
    ])
  }
  lifecycle {
    create_before_destroy = true
  }
}

# Model keys are added after the installation, so they are never in Terraform's
# state.
resource "google_secret_manager_secret" "keys" {
  secret_id = "${var.name}-keys"
  replication {
    auto {}
  }
  deletion_protection = false
  depends_on          = [google_project_service.needed]
}

resource "google_storage_bucket" "results" {
  name                        = "${var.project}-${var.name}"
  location                    = local.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  # Removing the installation removes the results too. sandspec-cloud asks first.
  force_destroy = true
  dynamic "lifecycle_rule" {
    for_each = var.keep_results_days > 0 ? [var.keep_results_days] : []
    content {
      condition {
        age            = lifecycle_rule.value
        matches_prefix = ["runs/"]
      }
      action {
        type = "Delete"
      }
    }
  }
  depends_on = [google_project_service.needed]
}

# Tells sandspec-cloud what is installed.
resource "google_storage_bucket_object" "install" {
  bucket       = google_storage_bucket.results.name
  name         = "install.json"
  content_type = "application/json"
  content = jsonencode({
    name         = var.name
    zone         = var.zone
    runner       = google_compute_instance_template.runner.name
    secret       = google_secret_manager_secret.keys.secret_id
    subnet       = google_compute_subnetwork.main.name
    repositories = var.repositories
    max_parallel = var.max_parallel
    max_hours    = var.max_hours
  })
}

# What the runner and the simulation in it may do. It may not use any service
# account, so it cannot give one to a VM.

resource "google_service_account" "runner" {
  account_id   = "${var.name}-runner"
  display_name = "sandspec runner"
  depends_on   = [google_project_service.needed]
}

# Google Cloud blocks the ID of a deleted role for weeks. Without this, nobody
# could install again after removing.
resource "random_id" "roles" {
  byte_length = 3
}

resource "google_project_iam_custom_role" "vms" {
  role_id     = "${local.role_name}_vms_${random_id.roles.hex}"
  title       = "sandspec: attempt VMs"
  description = "Create and delete VMs. Granted for VMs with the library's names only"
  permissions = [
    "compute.disks.create",
    "compute.disks.setLabels",
    "compute.instances.create",
    "compute.instances.delete",
    "compute.instances.get",
    "compute.instances.setLabels",
    "compute.instances.setMetadata",
    "compute.instances.setTags",
  ]
}

resource "google_project_iam_member" "runner_vms" {
  project = var.project
  role    = google_project_iam_custom_role.vms.id
  member  = google_service_account.runner.member
  condition {
    title      = "attempt VMs only"
    expression = "resource.name.startsWith('${local.instances}/simbox-') || resource.name.startsWith('${local.disks}/simbox-')"
  }
}

resource "google_project_iam_custom_role" "leave" {
  role_id     = "${local.role_name}_leave_${random_id.roles.hex}"
  title       = "sandspec: delete runners"
  permissions = ["compute.instances.delete"]
}

resource "google_project_iam_member" "runner_leave" {
  project = var.project
  role    = google_project_iam_custom_role.leave.id
  member  = google_service_account.runner.member
  condition {
    title      = "runner VMs only"
    expression = "resource.name.startsWith('${local.instances}/${var.name}-run-')"
  }
}

# Google Cloud cannot limit these to some VMs. They change nothing.
resource "google_project_iam_custom_role" "look" {
  role_id = "${local.role_name}_look_${random_id.roles.hex}"
  title   = "sandspec: see VMs and templates"
  permissions = [
    "compute.instanceTemplates.get",
    "compute.instanceTemplates.useReadOnly",
    "compute.instances.list",
    "compute.projects.get",
    "compute.zoneOperations.get",
    "compute.zones.get",
    "compute.zones.list",
  ]
}

resource "google_project_iam_member" "runner_look" {
  project = var.project
  role    = google_project_iam_custom_role.look.id
  member  = google_service_account.runner.member
}

resource "google_project_iam_custom_role" "subnet" {
  role_id     = "${local.role_name}_subnet_${random_id.roles.hex}"
  title       = "sandspec: use its network"
  permissions = ["compute.subnetworks.use", "compute.subnetworks.useExternalIp"]
}

resource "google_compute_subnetwork_iam_member" "runner" {
  subnetwork = google_compute_subnetwork.main.name
  region     = local.region
  role       = google_project_iam_custom_role.subnet.id
  member     = google_service_account.runner.member
}

resource "google_secret_manager_secret_iam_member" "runner" {
  for_each  = toset(["roles/secretmanager.secretAccessor", "roles/secretmanager.viewer"])
  secret_id = google_secret_manager_secret.keys.id
  role      = each.key
  member    = google_service_account.runner.member
}

resource "google_storage_bucket_iam_member" "runner" {
  bucket = google_storage_bucket.results.name
  role   = "roles/storage.objectUser"
  member = google_service_account.runner.member
}

# People who may start comparisons without administering the project. Starting a
# runner needs the right to use its account, so they can reach the model keys.

resource "google_project_iam_member" "starter_look" {
  for_each = toset(var.starters)
  project  = var.project
  role     = google_project_iam_custom_role.look.id
  member   = each.key
}

resource "google_project_iam_member" "starter_vms" {
  for_each = toset(var.starters)
  project  = var.project
  role     = google_project_iam_custom_role.vms.id
  member   = each.key
  condition {
    title      = "runner VMs only"
    expression = "resource.name.startsWith('${local.instances}/${var.name}-run-') || resource.name.startsWith('${local.disks}/${var.name}-run-')"
  }
}

resource "google_compute_subnetwork_iam_member" "starter" {
  for_each   = toset(var.starters)
  subnetwork = google_compute_subnetwork.main.name
  region     = local.region
  role       = google_project_iam_custom_role.subnet.id
  member     = each.key
}

resource "google_service_account_iam_member" "starter" {
  for_each           = toset(var.starters)
  service_account_id = google_service_account.runner.name
  role               = "roles/iam.serviceAccountUser"
  member             = each.key
}

resource "google_storage_bucket_iam_member" "starter" {
  for_each = toset(var.starters)
  bucket   = google_storage_bucket.results.name
  role     = "roles/storage.objectUser"
  member   = each.key
}

output "bucket" {
  description = "Results. Removing the installation deletes them."
  value       = google_storage_bucket.results.name
}

output "secret" {
  description = "Put your model keys here, with sandspec-cloud keys set"
  value       = google_secret_manager_secret.keys.secret_id
}
