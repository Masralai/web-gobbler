output "public_ip" {
  value = oci_core_public_ip.main.ip_address
}

output "ssh_command" {
  value = "ssh -i ~/.ssh/web-gobbler_oci ubuntu@${oci_core_public_ip.main.ip_address}"
}

output "demo_url" {
  value = "https://${var.domain}"
}
