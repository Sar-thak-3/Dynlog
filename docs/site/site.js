// "On this page" links, copy buttons and the mobile menu. No dependencies.
(function () {
  var toc = document.getElementById("toc");
  var headings = document.querySelectorAll("article h2[id], article h3[id]");
  var links = [];
  headings.forEach(function (h) {
    var li = document.createElement("li");
    li.className = h.tagName.toLowerCase();
    var a = document.createElement("a");
    a.href = "#" + h.id;
    a.textContent = h.textContent;
    li.appendChild(a);
    toc.appendChild(li);
    links.push(a);
  });
  if (!headings.length) document.querySelector(".toc").style.visibility = "hidden";

  function highlight() {
    var current = -1;
    headings.forEach(function (h, i) { if (h.getBoundingClientRect().top < 100) current = i; });
    links.forEach(function (a, i) { a.classList.toggle("current", i === current); });
  }
  document.addEventListener("scroll", highlight, { passive: true });
  highlight();

  document.querySelectorAll(".code .copy").forEach(function (button) {
    button.addEventListener("click", function () {
      var text = button.parentElement.querySelector("code").textContent;
      navigator.clipboard.writeText(text).then(function () {
        button.textContent = "Copied";
        setTimeout(function () { button.textContent = "Copy"; }, 1200);
      });
    });
  });

  var menu = document.querySelector(".menu");
  menu.addEventListener("click", function () {
    var open = document.body.classList.toggle("nav-open");
    menu.setAttribute("aria-expanded", open ? "true" : "false");
  });
})();
