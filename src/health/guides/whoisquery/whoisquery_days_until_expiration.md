### Understand the alert

This alert indicates that your domain name registration is close to its expiration date. By default, it triggers a warning when fewer than 30 days remain and becomes critical when fewer than 15 days remain. You can change both thresholds for each domain with `days_until_expiration_warning` and `days_until_expiration_critical` in `go.d/whoisquery.conf`. If you do not renew the domain registration, it will be deactivated, and you might lose ownership of the domain.

### What does domain name expiration mean?

Domain names are registered for a limited period, usually between 1 and 10 years. When the registration period comes to an end, you need to renew it if you want to continue using the domain. If you fail to renew the domain, it will become inactive, and after a certain period (known as the grace period), it will be available for anyone else to register. This might result in losing access to your website and email services associated with the domain.

### Troubleshoot the alert

1. Verify domain expiration date: To verify the current expiration date of your domain, you can conduct a WHOIS search by visiting whois.icann.org. This will provide you with details about your domain, including the registrar information, registration date, and expiration date.

2. Contact your domain registrar: If you want to renew your domain, contact your domain registrar (or reseller) as soon as possible to discuss the renewal options available to you. You can find the contact information for your domain registrar in the WHOIS search results.

3. Renew your domain: Once you have contacted your domain registrar, follow their instructions to renew your domain. It's a good idea to renew it for a longer period to avoid the risk of domain expiration in the near future.

4. Review domain auto-renewal settings: Many registrars offer an auto-renewal option, which can help you avoid domain expiration by automatically renewing the domain before it expires. Make sure to review your account settings and enable auto-renewal if you wish to take advantage of this feature.

5. Monitor the domain renewal process: After renewing your domain, verify that the updated expiration date is reflected in the WHOIS search results. Keep an eye on this to ensure that the renewal process has been completed successfully.

### Useful resources

1. [ICANN WHOIS Search](https://whois.icann.org)
2. [ICANN-Accredited Registrar List](https://www.icann.org/registrar-reports/accredited-list.html)
3. [How to Renew Your Domain Name Registration](https://www.icann.org/resources/pages/renewal-registrant-2016-02-04-en)
4. [What to Do If Your Domain Name Expires](https://www.icann.org/resources/pages/existing-registrant-2016-06-01-en)