import QtQuick 2.0
import calamares.slideshow 1.0

Presentation {
    id: presentation

    Slide {
        anchors.fill: parent
        Text {
            anchors.centerIn: parent
            text: qsTr("Installing ScarLiXoS — your self-hosted AI home cloud.")
            wrapMode: Text.WordWrap
            horizontalAlignment: Text.AlignHCenter
        }
    }

    function onActivate() { presentation.currentSlide = 0; }
    function onLeave() {}
}
