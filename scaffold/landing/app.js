// Forge landing scaffold — vanilla JS, no dependencies, no build step.
// The contact form is local-only (no network): validate, then show the
// success message. QA stage (WP-6) clicks these id hooks:
//   #contact-form #contact-name #contact-phone #contact-message
//   #contact-submit #form-error #form-success #hero-cta
(function () {
  "use strict";

  var form = document.getElementById("contact-form");
  if (!form) return;

  var name = document.getElementById("contact-name");
  var contact = document.getElementById("contact-phone");
  var message = document.getElementById("contact-message");
  var errorBox = document.getElementById("form-error");
  var successBox = document.getElementById("form-success");

  form.addEventListener("submit", function (event) {
    event.preventDefault();
    var valid =
      name.value.trim().length > 0 &&
      contact.value.trim().length > 0 &&
      message.value.trim().length > 0;

    errorBox.hidden = valid;
    successBox.hidden = !valid;

    if (valid) {
      form.reset();
      // Marker for automated checks: form submission was handled.
      form.setAttribute("data-submitted", "true");
    }
  });

  var year = document.getElementById("footer-year");
  if (year) year.textContent = String(new Date().getFullYear());
})();
